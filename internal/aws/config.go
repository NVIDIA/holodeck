/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package aws

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/ssocreds"

	"github.com/NVIDIA/holodeck/internal/logger"
)

// preferSSOWarnOnce limits the prefer-SSO warning to one per process:
// holodeck list loads a config for every cached AWS instance.
var preferSSOWarnOnce sync.Once

const preferSSOWarning = "AWS profile %q has SSO configured and static keys in the shared " +
	"credentials file; using SSO, as the aws CLI does. Remove the static keys from the " +
	"credentials file to silence this warning."

// LoadConfig loads the AWS SDK configuration for region through the SDK
// default chain, with one change: when the active profile in the config file
// is a complete SSO profile AND the default shared credentials file holds
// static keys for it, the credentials come from SSO, as the aws CLI does,
// and a warning is logged. The Go SDK otherwise lets those (often stale)
// keys shadow the SSO login.
//
// A complete SSO profile has sso_account_id and sso_role_name, plus either
// sso_session or the legacy sso_start_url and sso_region, all in the config
// file: the SSO reload reads no credentials file, so values found only there
// would give a provider with an empty account or role. The credentials
// file must not override any SSO field either: the aws CLI reads the merged
// profile, so the reload would use a different account or role. Any other
// layout keeps the default chain, without a warning.
//
// The SSO preference applies only when nothing explicit overrides it: no
// static keys in the environment, no AWS_SHARED_CREDENTIALS_FILE, and no
// role_arn on the profile. If the reload fails or does not actually resolve
// to SSO, the default chain is used unchanged and nothing is logged. This
// follows the aws CLI order, so a profile that also has credential_process,
// or a container credentials URI in the environment, still prefers SSO.
//
// Only the credentials change. Every other setting (region, use_fips_endpoint,
// ca_bundle, max_attempts, ...) comes from the full default load of both
// files, and an error from that load is returned as is. The SSO clients use
// the same CA bundle, FIPS and retry settings.
//
// The warning is written once per process to the logger's Out writer
// (os.Stderr by default), never to stdout, which carries machine-readable
// output such as holodeck list -o json.
//
// LoadConfig never retrieves credentials; they stay lazy.
func LoadConfig(ctx context.Context, log *logger.FunLogger, region string) (aws.Config, error) {
	env, err := config.NewEnvConfig()
	if err != nil {
		// LoadDefaultConfig parses the same environment and fails the same way.
		return config.LoadDefaultConfig(ctx, config.WithRegion(region))
	}

	// Resolve the shared file paths now, not from the SDK's
	// DefaultSharedConfigFiles, which are computed once at package init.
	// For a real process both give the same paths; resolving here keeps the
	// full load and the SSO reload below on the same config file.
	configFile := env.SharedConfigFile
	if configFile == "" {
		configFile = config.DefaultSharedConfigFilename()
	}
	explicitCredsFile := env.SharedCredentialsFile != ""
	credsFile := env.SharedCredentialsFile
	if !explicitCredsFile {
		credsFile = config.DefaultSharedCredentialsFilename()
	}

	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region),
		config.WithSharedConfigFiles([]string{configFile}),
		config.WithSharedCredentialsFiles([]string{credsFile}))
	if err != nil || explicitCredsFile || env.Credentials.HasKeys() {
		return cfg, err
	}
	// The merged profile the full load read, from both files.
	merged, ok := sharedConfigOf(cfg)
	if !ok || !merged.Credentials.HasKeys() || merged.RoleARN != "" {
		return cfg, nil
	}

	clientOpts, err := ssoClientOptions(cfg, env, merged)
	if err != nil {
		return cfg, nil
	}
	ssoCfg, err := config.LoadDefaultConfig(ctx, append(clientOpts,
		config.WithRegion(region),
		config.WithSharedConfigFiles([]string{configFile}),
		// An empty, non-nil list reads no credentials file at all.
		config.WithSharedCredentialsFiles([]string{}))...)
	if err != nil {
		return cfg, nil
	}
	// The config-file-only profile: the one the SSO provider was built from.
	configOnly, ok := sharedConfigOf(ssoCfg)
	if !ok || !completeSSOProfile(configOnly) || !sameSSOFields(merged, configOnly) ||
		!aws.IsCredentialsProvider(ssoCfg.Credentials, (*ssocreds.Provider)(nil)) {
		return cfg, nil
	}

	preferSSOWarnOnce.Do(func() { warnPreferSSO(log, merged.Profile) })
	cfg.Credentials = ssoCfg.Credentials
	return cfg, nil
}

// ssoClientOptions returns the CA bundle, FIPS and retry settings of the full
// load, for the SSO reload to use. The reload reads no credentials file, so
// its SSO clients would otherwise miss the settings that are only there.
// Load options win over the environment, so a value set there is left to it.
func ssoClientOptions(cfg aws.Config, env config.EnvConfig, merged config.SharedConfig) ([]func(*config.LoadOptions) error, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithRetryMaxAttempts(cfg.RetryMaxAttempts),
		config.WithRetryMode(cfg.RetryMode),
	}
	if env.UseFIPSEndpoint == aws.FIPSEndpointStateUnset {
		opts = append(opts, config.WithUseFIPSEndpoint(merged.UseFIPSEndpoint))
	}
	if env.CustomCABundle == "" && merged.CustomCABundle != "" {
		pem, err := os.ReadFile(merged.CustomCABundle)
		if err != nil {
			return nil, err
		}
		opts = append(opts, config.WithCustomCABundle(bytes.NewReader(pem)))
	}
	return opts, nil
}

// sharedConfigOf returns the shared-config profile among cfg's
// ConfigSources, as LoadDefaultConfig resolved it.
func sharedConfigOf(cfg aws.Config) (config.SharedConfig, bool) {
	for _, s := range cfg.ConfigSources {
		if sc, ok := s.(config.SharedConfig); ok {
			return sc, true
		}
	}
	return config.SharedConfig{}, false
}

// completeSSOProfile reports whether c names an SSO account and role, and
// an SSO session or the legacy start URL and region: everything the SSO
// credentials provider needs to request role credentials.
func completeSSOProfile(c config.SharedConfig) bool {
	if c.SSOAccountID == "" || c.SSORoleName == "" {
		return false
	}
	return c.SSOSessionName != "" || (c.SSOStartURL != "" && c.SSORegion != "")
}

// sameSSOFields reports whether a and b agree on every SSO field. The aws
// CLI reads SSO settings from the merged profile; when the credentials file
// overrides one, the config-file-only reload would sign in as a different
// account or role than the aws CLI would.
func sameSSOFields(a, b config.SharedConfig) bool {
	return a.SSOSessionName == b.SSOSessionName &&
		a.SSOAccountID == b.SSOAccountID &&
		a.SSORoleName == b.SSORoleName &&
		a.SSOStartURL == b.SSOStartURL &&
		a.SSORegion == b.SSORegion
}

// warnPreferSSO writes the prefer-SSO warning to the logger's Out writer,
// or os.Stderr without a logger. Unlike FunLogger.Info it ignores quiet
// mode: the user's credentials changed.
func warnPreferSSO(log *logger.FunLogger, profile string) {
	var w io.Writer = os.Stderr
	if log != nil && log.Out != nil {
		w = log.Out
	}
	fmt.Fprintf(w, "warning: "+preferSSOWarning+"\n", profile) //nolint:errcheck // best-effort warning
}
