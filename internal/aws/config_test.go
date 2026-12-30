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

package aws_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/ssocreds"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/logger"
)

// captureStdout returns what fn wrote to os.Stdout. FunLogger.Warning
// prints with fmt.Printf, so this is the only way to observe it (same
// pattern as cmd/cli/list/list_test.go).
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	defer func() { os.Stdout = old }()

	fn()

	require.NoError(t, w.Close())
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	require.NoError(t, err)
	return buf.String()
}

func preferSSOWarning(profile string) string {
	return "AWS profile \"" + profile + "\" has SSO configured and static keys in the " +
		"shared credentials file; using SSO, as the aws CLI does. Remove the static keys " +
		"from the credentials file to silence this warning."
}

const staticKeys = "aws_access_key_id = AKIAHOLODECKFAKE0001\n" +
	"aws_secret_access_key = holodeck-fake-secret\n"

const defaultSSOSessionConfig = `[default]
sso_session = s
sso_account_id = 123456789012
sso_role_name = HolodeckTest

[sso-session s]
sso_start_url = ` + testStartURL + `
sso_region = us-east-1
sso_registration_scopes = sso:account:access
`

const roleARN = "role_arn = arn:aws:iam::123456789012:role/Target\n"

// sessionOnlyConfig names an sso_session but no account or role: the SDK
// still reports it as SSO, yet its provider could never return credentials.
const sessionOnlyConfig = `[default]
sso_session = s

[sso-session s]
sso_start_url = ` + testStartURL + `
sso_region = us-east-1
sso_registration_scopes = sso:account:access
`

const legacySSOConfig = `[default]
sso_start_url = ` + testStartURL + `
sso_region = us-east-1
sso_account_id = 123456789012
sso_role_name = HolodeckTest
`

const ssoAccountAndRole = "sso_account_id = 123456789012\nsso_role_name = HolodeckTest\n"

// withDefault inserts extra lines at the top of the [default] section of an
// SSO config.
func withDefault(cfg, lines string) string {
	return strings.Replace(cfg, "[default]\n", "[default]\n"+lines, 1)
}

// loadResult is one LoadConfig call: its results, and what it wrote to
// stdout and to the logger's stderr writer.
type loadResult struct {
	cfg    aws.Config
	err    error
	stdout string
	stderr string
}

// loadConfig runs LoadConfig with a logger whose Out is a buffer, re-arming
// the once-per-process warning first.
func loadConfig(t *testing.T) loadResult {
	t.Helper()
	internalaws.ResetPreferSSOWarning()
	log := logger.NewLogger()
	var stderr bytes.Buffer
	log.Out = &stderr
	var cfg aws.Config
	var err error
	stdout := captureStdout(t, func() {
		cfg, err = internalaws.LoadConfig(context.Background(), log, "us-west-2")
	})
	return loadResult{cfg: cfg, err: err, stdout: stdout, stderr: stderr.String()}
}

// TestLoadConfigCredentialPrecedence pins which credentials provider
// LoadConfig hands out, as EXACT SDK credential sources, and how many
// warnings it prints. It inspects the provider only and never calls
// Retrieve, so no token is read and nothing leaves the machine.
//
// The rule matches the aws CLI (botocore) order, as chosen for holodeck:
// SSO wins over static keys from the shared credentials file, including
// when the profile also has credential_process (A2) or a container URI is
// set (A7). It must NOT flip when the profile assumes a role (A1, A1b,
// A1c, A4, A5), when web identity comes from the environment (A6), or when
// the profile does not exist (A9).
//
// AWS_CONFIG_FILE and AWS_SHARED_CREDENTIALS_FILE are UNSET (except where a
// case sets one) so LoadConfig takes the default ~/.aws paths, under the
// isolated HOME.
func TestLoadConfigCredentialPrecedence(t *testing.T) {
	const (
		envVars        = aws.CredentialSourceEnvVars
		envWebID       = aws.CredentialSourceEnvVarsSTSWebIDToken
		assumeRole     = aws.CredentialSourceSTSAssumeRole
		profile        = aws.CredentialSourceProfile
		sourceProfile  = aws.CredentialSourceProfileSourceProfile
		profileSSO     = aws.CredentialSourceProfileSSO
		profileSSOLegy = aws.CredentialSourceProfileSSOLegacy
		ssoLegacy      = aws.CredentialSourceSSOLegacy
	)
	// sso-session profiles also carry the legacy labels, because
	// hasLegacySSOConfiguration is true whenever sso_account_id is set.
	ssoSession := []aws.CredentialSource{profileSSOLegy, ssoLegacy, profileSSO}
	fakeEnvKeys := map[string]string{ //nolint:gosec // G101: fake credentials, never sent anywhere
		"AWS_ACCESS_KEY_ID":     "AKIAHOLODECKFAKEENV1",
		"AWS_SECRET_ACCESS_KEY": "holodeck-fake-env-secret",
	}
	tests := []struct {
		name        string
		config      string // ~/.aws/config, "" = no file
		credentials string // ~/.aws/credentials, "" = no file
		noAWSDir    bool
		env         map[string]string
		explicitCF  string // AWS_SHARED_CREDENTIALS_FILE contents, set explicitly
		customCfg   string // AWS_CONFIG_FILE=$HOME/custom-config contents, set explicitly
		wantSSO     bool
		wantSources []aws.CredentialSource
		wantErr     string
		warnProfile string // "" = no warning
	}{
		{
			name:        "P1 SSO in config and static keys in credentials file prefers SSO",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys,
			wantSSO:     true, wantSources: ssoSession, warnProfile: "default",
		},
		{
			name:        "P2 only static keys in credentials file stays static",
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name:    "P3 only SSO in config resolves SSO without a warning",
			config:  defaultSSOSessionConfig,
			wantSSO: true, wantSources: ssoSession,
		},
		{
			name:        "P4 env static keys win over both files",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys,
			env:         fakeEnvKeys,
			wantSources: []aws.CredentialSource{envVars},
		},
		{
			name:        "P5 explicit AWS_SHARED_CREDENTIALS_FILE is respected",
			config:      defaultSSOSessionConfig,
			explicitCF:  "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name: "P6 AWS_PROFILE=dev with SSO and static keys prefers SSO for dev",
			config: `[profile dev]
sso_start_url = ` + testStartURL + `
sso_region = us-east-1
sso_account_id = 123456789012
sso_role_name = HolodeckTest
`,
			credentials: "[default]\n" + staticKeys + "\n[dev]\n" + staticKeys,
			env:         map[string]string{"AWS_PROFILE": "dev"},
			wantSSO:     true,
			wantSources: []aws.CredentialSource{profileSSOLegy, ssoLegacy},
			warnProfile: "dev",
		},
		{
			name:        "P7 no ~/.aws at all with env static keys",
			noAWSDir:    true,
			env:         fakeEnvKeys,
			wantSources: []aws.CredentialSource{envVars},
		},
		{
			// The keys live in the config file, so dropping the credentials
			// file cannot make SSO win; there must be no false warning.
			name:        "P8 static keys in the config file next to SSO stay static without a warning",
			config:      withDefault(defaultSSOSessionConfig, staticKeys),
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name:        "A1 role_arn and source_profile in the credentials file do not flip",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys + roleARN + "source_profile = base\n\n[base]\n" + staticKeys,
			wantSources: []aws.CredentialSource{sourceProfile, profile, assumeRole},
		},
		{
			// Dropping the credentials file would also drop this role_arn:
			// holodeck would sign as the bare SSO identity instead.
			name:        "A1b role_arn without source_profile in the credentials file does not flip",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys + roleARN,
			wantSources: []aws.CredentialSource{profile, assumeRole},
		},
		{
			name:        "A1c role_arn in the config file does not flip",
			config:      withDefault(defaultSSOSessionConfig, roleARN),
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile, assumeRole},
		},
		{
			name:        "A2 credential_process with SSO and credentials-file keys flips, as the aws CLI does",
			config:      withDefault(defaultSSOSessionConfig, "credential_process = /bin/false\n"),
			credentials: "[default]\n" + staticKeys,
			wantSSO:     true, wantSources: ssoSession, warnProfile: "default",
		},
		{
			name: "A4 web_identity_token_file with role_arn in the config does not flip",
			config: withDefault(defaultSSOSessionConfig,
				roleARN+"web_identity_token_file = /nonexistent-token\n"),
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile, assumeRole},
		},
		{
			name: "A5 credential_source with role_arn does not flip",
			config: withDefault(defaultSSOSessionConfig,
				roleARN+"credential_source = Ec2InstanceMetadata\n"),
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile, assumeRole},
		},
		{
			name:        "A6 web identity in the environment does not flip",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys,
			env: map[string]string{
				"AWS_WEB_IDENTITY_TOKEN_FILE": "/nonexistent-token",
				"AWS_ROLE_ARN":                "arn:aws:iam::123456789012:role/Target",
			},
			wantSources: []aws.CredentialSource{envWebID},
		},
		{
			name:        "A7 a container credentials URI with SSO and credentials-file keys flips, as the aws CLI does",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys,
			env: map[string]string{ //nolint:gosec // G101: a closed local URL, not a credential
				"AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://127.0.0.1:9/creds",
			},
			wantSSO: true, wantSources: ssoSession, warnProfile: "default",
		},
		{
			// The aws CLI (2.32.30) keeps the static keys for this layout.
			name:        "R1 sso_session without account or role keeps the static keys without a warning",
			config:      sessionOnlyConfig,
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name: "R1b sso_session and account without a role keeps the static keys without a warning",
			config: withDefault(sessionOnlyConfig,
				"sso_account_id = 123456789012\n"),
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name: "R1d sso_session and role without an account keeps the static keys without a warning",
			config: withDefault(sessionOnlyConfig,
				"sso_role_name = HolodeckTest\n"),
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name: "R1c legacy start_url and region without account or role keeps the static keys",
			config: "[default]\nsso_start_url = " + testStartURL +
				"\nsso_region = us-east-1\n",
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile},
		},
		{
			// The SSO reload reads no credentials file, so an account and
			// role found only there would give an empty-account provider.
			name:        "R2 account and role only in the credentials file keep the static keys without a warning",
			config:      sessionOnlyConfig,
			credentials: "[default]\n" + staticKeys + ssoAccountAndRole,
			wantSources: []aws.CredentialSource{profile},
		},
		{
			// The aws CLI merges both files, so it would use 222222222222 and
			// OtherRole; the SSO reload would use the config file's account
			// and role, a different identity. Keep the static keys instead.
			name:   "RA SSO fields overridden in the credentials file keep the static keys without a warning",
			config: defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys +
				"sso_account_id = 222222222222\nsso_role_name = OtherRole\n",
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name:        "RA1 only sso_account_id overridden in the credentials file keeps the static keys",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys + "sso_account_id = 222222222222\n",
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name:        "RA2 only sso_role_name overridden in the credentials file keeps the static keys",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys + "sso_role_name = OtherRole\n",
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name: "RA3 sso_session overridden in the credentials file keeps the static keys",
			config: defaultSSOSessionConfig + "\n[sso-session other]\nsso_start_url = " + testStartURL +
				"\nsso_region = us-east-1\nsso_registration_scopes = sso:account:access\n",
			credentials: "[default]\n" + staticKeys + "sso_session = other\n",
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name:   "RA4 legacy sso_start_url overridden in the credentials file keeps the static keys",
			config: legacySSOConfig,
			credentials: "[default]\n" + staticKeys +
				"sso_start_url = https://holodeck-sso-other.awsapps.com/start\n",
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name:        "RA5 legacy sso_region overridden in the credentials file keeps the static keys",
			config:      legacySSOConfig,
			credentials: "[default]\n" + staticKeys + "sso_region = us-west-2\n",
			wantSources: []aws.CredentialSource{profile},
		},
		{
			name:        "R3 a complete legacy SSO profile in the config file flips (positive control)",
			config:      legacySSOConfig,
			credentials: "[default]\n" + staticKeys,
			wantSSO:     true,
			wantSources: []aws.CredentialSource{profileSSOLegy, ssoLegacy},
			warnProfile: "default",
		},
		{
			name:        "R4 AWS_CONFIG_FILE at a non-default path is the config file read",
			customCfg:   defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys,
			wantSSO:     true, wantSources: ssoSession, warnProfile: "default",
		},
		{
			// The decoy SSO profile in the default ~/.aws/config is not the
			// config file in use; the role_arn in AWS_CONFIG_FILE is.
			name:        "R4b a role_arn in a non-default AWS_CONFIG_FILE does not flip",
			config:      defaultSSOSessionConfig,
			customCfg:   withDefault(defaultSSOSessionConfig, roleARN),
			credentials: "[default]\n" + staticKeys,
			wantSources: []aws.CredentialSource{profile, assumeRole},
		},
		{
			name:        "A9 a missing profile fails like the SDK, without a warning",
			config:      defaultSSOSessionConfig,
			credentials: "[default]\n" + staticKeys,
			env:         map[string]string{"AWS_PROFILE": "nope"},
			wantErr:     "failed to get shared config profile, nope",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := isolateAWSEnv(t)
			// isolateAWSEnv pins both file env vars; unset them so the
			// default-path logic is what runs. t.Setenv restores them.
			require.NoError(t, os.Unsetenv("AWS_CONFIG_FILE"))
			require.NoError(t, os.Unsetenv("AWS_SHARED_CREDENTIALS_FILE"))
			if tc.noAWSDir {
				require.NoError(t, os.RemoveAll(filepath.Join(home, ".aws")))
			}
			if tc.config != "" {
				writeFile(t, filepath.Join(home, ".aws", "config"), tc.config)
			}
			if tc.credentials != "" {
				writeFile(t, filepath.Join(home, ".aws", "credentials"), tc.credentials)
			}
			if tc.explicitCF != "" {
				path := filepath.Join(home, "explicit-credentials")
				writeFile(t, path, tc.explicitCF)
				t.Setenv("AWS_SHARED_CREDENTIALS_FILE", path)
			}
			if tc.customCfg != "" {
				path := filepath.Join(home, "custom-config")
				writeFile(t, path, tc.customCfg)
				t.Setenv("AWS_CONFIG_FILE", path)
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			r := loadConfig(t)
			cfg, err, stdout, stderr := r.cfg, r.err, r.stdout, r.stderr
			assert.Empty(t, stdout, "nothing may go to stdout")
			if tc.warnProfile == "" {
				assert.Empty(t, stderr, "no warning expected")
			} else {
				assert.Equal(t, 1, strings.Count(stderr, preferSSOWarning(tc.warnProfile)),
					"warning exactly once on stderr; stderr=%q", stderr)
				assert.Equal(t, 1, strings.Count(stderr, "\n"), "exactly one line; stderr=%q", stderr)
			}
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, tc.wantErr, err.Error())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "us-west-2", cfg.Region)

			creds, ok := cfg.Credentials.(*aws.CredentialsCache)
			require.True(t, ok, "credentials must be a *aws.CredentialsCache, got %T", cfg.Credentials)
			assert.Equal(t, tc.wantSSO, creds.IsCredentialsProvider((*ssocreds.Provider)(nil)),
				"SSO provider; sources=%v", creds.ProviderSources())
			assert.Equal(t, tc.wantSources, creds.ProviderSources())
		})
	}
}

// TestLoadConfigWarnsOncePerProcess covers holodeck list, which loads a
// config for every cached AWS instance: the warning must appear once per
// process, on stderr, and never on stdout (list -o json must stay JSON).
func TestLoadConfigWarnsOncePerProcess(t *testing.T) {
	home := isolateAWSEnv(t)
	require.NoError(t, os.Unsetenv("AWS_CONFIG_FILE"))
	require.NoError(t, os.Unsetenv("AWS_SHARED_CREDENTIALS_FILE"))
	writeFile(t, filepath.Join(home, ".aws", "config"), defaultSSOSessionConfig)
	writeFile(t, filepath.Join(home, ".aws", "credentials"), "[default]\n"+staticKeys)

	internalaws.ResetPreferSSOWarning()
	log := logger.NewLogger()
	var stderr bytes.Buffer
	log.Out = &stderr
	stdout := captureStdout(t, func() {
		for i := 0; i < 3; i++ {
			cfg, err := internalaws.LoadConfig(context.Background(), log, "us-west-2")
			require.NoError(t, err)
			assert.True(t, aws.IsCredentialsProvider(cfg.Credentials, (*ssocreds.Provider)(nil)),
				"call %d must still prefer SSO", i+1)
		}
	})
	assert.Empty(t, stdout, "nothing may go to stdout")
	assert.Equal(t, 1, strings.Count(stderr.String(), preferSSOWarning("default")), "stderr=%q", stderr.String())
	assert.Equal(t, 1, strings.Count(stderr.String(), "\n"), "stderr=%q", stderr.String())
}

// selfSignedPEM returns a freshly generated self-signed CA certificate, PEM
// encoded, so a ca_bundle fixture parses without reading any system file.
func selfSignedPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "holodeck-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// sharedConfigOf returns the shared-config profile an aws.Config was loaded
// from.
func sharedConfigOf(t *testing.T, cfg aws.Config) config.SharedConfig {
	t.Helper()
	for _, s := range cfg.ConfigSources {
		if sc, ok := s.(config.SharedConfig); ok {
			return sc
		}
	}
	require.FailNow(t, "no config.SharedConfig in ConfigSources")
	return config.SharedConfig{}
}

// rootCAs returns the custom root CA pool of cfg's HTTP client, or nil.
func rootCAs(t *testing.T, cfg aws.Config) *x509.CertPool {
	t.Helper()
	client, ok := cfg.HTTPClient.(*awshttp.BuildableClient)
	require.True(t, ok, "HTTPClient must be an *awshttp.BuildableClient, got %T", cfg.HTTPClient)
	tr := client.GetTransport()
	if tr.TLSClientConfig == nil {
		return nil
	}
	return tr.TLSClientConfig.RootCAs
}

// TestLoadConfigKeepsCredentialsFileSettings: when LoadConfig prefers SSO,
// only the credentials change. use_fips_endpoint, max_attempts and
// ca_bundle in the credentials file still apply, exactly as
// LoadDefaultConfig gives them on the same files; dropping them would
// silently leave FIPS endpoints and the corporate CA bundle.
func TestLoadConfigKeepsCredentialsFileSettings(t *testing.T) {
	home := isolateAWSEnv(t)
	require.NoError(t, os.Unsetenv("AWS_CONFIG_FILE"))
	require.NoError(t, os.Unsetenv("AWS_SHARED_CREDENTIALS_FILE"))
	caPEM := selfSignedPEM(t)
	caPath := filepath.Join(home, "ca.pem")
	writeFile(t, caPath, string(caPEM))
	configPath := filepath.Join(home, ".aws", "config")
	credsPath := filepath.Join(home, ".aws", "credentials")
	writeFile(t, configPath, defaultSSOSessionConfig)
	writeFile(t, credsPath, "[default]\n"+staticKeys+
		"use_fips_endpoint = true\nmax_attempts = 9\nca_bundle = "+caPath+"\n")

	base, err := config.LoadDefaultConfig(context.Background(), config.WithRegion("us-west-2"),
		config.WithSharedConfigFiles([]string{configPath}),
		config.WithSharedCredentialsFiles([]string{credsPath}))
	require.NoError(t, err)

	r := loadConfig(t)
	require.NoError(t, r.err)
	assert.True(t, aws.IsCredentialsProvider(r.cfg.Credentials, (*ssocreds.Provider)(nil)),
		"the SSO provider must be used")
	assert.Equal(t, 1, strings.Count(r.stderr, preferSSOWarning("default")), "stderr=%q", r.stderr)

	sc := sharedConfigOf(t, r.cfg)
	assert.Equal(t, aws.FIPSEndpointStateEnabled, sc.UseFIPSEndpoint)
	assert.Equal(t, 9, sc.RetryMaxAttempts)
	assert.Equal(t, caPath, sc.CustomCABundle)
	assert.Equal(t, sharedConfigOf(t, base), sc, "the profile settings must equal LoadDefaultConfig's")

	assert.Equal(t, 9, r.cfg.RetryMaxAttempts)
	assert.Equal(t, base.RetryMaxAttempts, r.cfg.RetryMaxAttempts)
	assert.Equal(t, aws.FIPSEndpointStateEnabled,
		ec2.NewFromConfig(r.cfg).Options().EndpointOptions.UseFIPSEndpoint)

	want := x509.NewCertPool()
	require.True(t, want.AppendCertsFromPEM(caPEM))
	got := rootCAs(t, r.cfg)
	require.NotNil(t, got, "the custom CA bundle must reach the HTTP client")
	assert.True(t, want.Equal(got), "root CAs must be exactly the ca_bundle certificate")
	assert.True(t, rootCAs(t, base).Equal(got), "root CAs must equal LoadDefaultConfig's")
}

// TestLoadConfigSSOClientUsesCredentialsFileSettings: the SSO client behind
// the preferred SSO credentials uses the CA bundle, FIPS and retry settings of
// the credentials file, as every other client does.
func TestLoadConfigSSOClientUsesCredentialsFileSettings(t *testing.T) {
	const roleCredentials = `{"roleCredentials":{"accessKeyId":"AKIAHOLODECKFAKESSO1",` +
		`"secretAccessKey":"fake","sessionToken":"fake","expiration":4102444800000}}`

	tests := []struct {
		name         string
		config       string // extra lines of the profile in ~/.aws/config
		keysFile     string // extra lines of the profile in ~/.aws/credentials
		env          map[string]string
		status       int
		wantErr      string
		wantRequests int32
	}{
		{
			name:         "ca_bundle",
			keysFile:     "ca_bundle = server.pem\n",
			status:       http.StatusOK,
			wantRequests: 1,
		},
		{
			name:         "ca_bundle wins over the config file",
			config:       "ca_bundle = other.pem\n",
			keysFile:     "ca_bundle = server.pem\n",
			status:       http.StatusOK,
			wantRequests: 1,
		},
		{
			name:     "AWS_CA_BUNDLE wins over ca_bundle",
			keysFile: "ca_bundle = server.pem\nmax_attempts = 1\n",
			env:      map[string]string{"AWS_CA_BUNDLE": "other.pem"},
			wantErr:  "x509",
		},
		{
			name:         "max_attempts",
			keysFile:     "ca_bundle = server.pem\nmax_attempts = 2\n",
			status:       http.StatusInternalServerError,
			wantErr:      "exceeded maximum number of attempts, 2",
			wantRequests: 2,
		},
		{
			// The SDK refuses FIPS with a custom endpoint, before any request.
			name:     "use_fips_endpoint",
			keysFile: "ca_bundle = server.pem\nuse_fips_endpoint = true\n",
			wantErr:  "FIPS and custom endpoint are not supported",
		},
		{
			name:         "AWS_USE_FIPS_ENDPOINT wins over use_fips_endpoint",
			keysFile:     "ca_bundle = server.pem\nuse_fips_endpoint = true\n",
			env:          map[string]string{"AWS_USE_FIPS_ENDPOINT": "false"},
			status:       http.StatusOK,
			wantRequests: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, roleCredentials)
			}))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.StartTLS()
			defer srv.Close()

			home := isolateAWSEnv(t)
			require.NoError(t, os.Unsetenv("AWS_CONFIG_FILE"))
			require.NoError(t, os.Unsetenv("AWS_SHARED_CREDENTIALS_FILE"))
			t.Setenv("AWS_ENDPOINT_URL_SSO", srv.URL)
			// The fixtures name the PEM files relative to HOME.
			abs := strings.NewReplacer("server.pem", filepath.Join(home, "server.pem"),
				"other.pem", filepath.Join(home, "other.pem"))
			for k, v := range tc.env {
				t.Setenv(k, abs.Replace(v))
			}
			writeFile(t, filepath.Join(home, "server.pem"), string(pem.EncodeToMemory(
				&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
			writeFile(t, filepath.Join(home, "other.pem"), string(selfSignedPEM(t)))
			writeFile(t, filepath.Join(home, ".aws", "config"),
				withDefault(legacySSOConfig, abs.Replace(tc.config)))
			writeFile(t, filepath.Join(home, ".aws", "credentials"),
				"[default]\n"+staticKeys+abs.Replace(tc.keysFile))
			writeFile(t, cachePath(home, testStartURL),
				`{"accessToken":"fake","expiresAt":"2100-01-01T00:00:00Z"}`)

			r := loadConfig(t)
			require.NoError(t, r.err)
			require.True(t, aws.IsCredentialsProvider(r.cfg.Credentials, (*ssocreds.Provider)(nil)))

			creds, err := r.cfg.Credentials.Retrieve(context.Background())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "AKIAHOLODECKFAKESSO1", creds.AccessKeyID)
			}
			assert.Equal(t, tc.wantRequests, requests.Load())
		})
	}
}

// TestLoadConfigRejectsInvalidCredentialsFileCABundle: an invalid ca_bundle
// in the credentials file fails LoadDefaultConfig, so it must fail
// LoadConfig the same way even when the profile would prefer SSO.
func TestLoadConfigRejectsInvalidCredentialsFileCABundle(t *testing.T) {
	home := isolateAWSEnv(t)
	require.NoError(t, os.Unsetenv("AWS_CONFIG_FILE"))
	require.NoError(t, os.Unsetenv("AWS_SHARED_CREDENTIALS_FILE"))
	caPath := filepath.Join(home, "bad.pem")
	writeFile(t, caPath, "not a certificate")
	configPath := filepath.Join(home, ".aws", "config")
	credsPath := filepath.Join(home, ".aws", "credentials")
	writeFile(t, configPath, defaultSSOSessionConfig)
	writeFile(t, credsPath, "[default]\n"+staticKeys+"ca_bundle = "+caPath+"\n")

	_, baseErr := config.LoadDefaultConfig(context.Background(), config.WithRegion("us-west-2"),
		config.WithSharedConfigFiles([]string{configPath}),
		config.WithSharedCredentialsFiles([]string{credsPath}))
	require.Error(t, baseErr)
	assert.Contains(t, baseErr.Error(), "failed to load custom CA bundle PEM file")

	r := loadConfig(t)
	require.Error(t, r.err, "LoadConfig must reject the ca_bundle that LoadDefaultConfig rejects")
	assert.Equal(t, baseErr.Error(), r.err.Error())
	assert.Empty(t, r.stderr, "no warning on a failed load")
}

// TestLoadConfigReturnsEnvParseError: an environment the SDK cannot parse
// must fail LoadConfig with LoadDefaultConfig's own error, never with an
// empty config and a nil error.
func TestLoadConfigReturnsEnvParseError(t *testing.T) {
	isolateAWSEnv(t)
	t.Setenv("AWS_USE_FIPS_ENDPOINT", "maybe")

	_, baseErr := config.LoadDefaultConfig(context.Background(), config.WithRegion("us-west-2"))
	require.Error(t, baseErr)

	r := loadConfig(t)
	require.Error(t, r.err)
	assert.Equal(t, baseErr.Error(), r.err.Error())
}

// TestLoadConfigReadsCallTimeHome: the SDK computes its default file paths
// once, from HOME at package init. LoadConfig resolves them when it is
// called and passes them to both the full load and the SSO reload, so the
// two read the same files. Here HOME moves after init, and the SDK's
// package-init paths point at an empty isolated HOME.
func TestLoadConfigReadsCallTimeHome(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		wantSSO     bool
		wantSources []aws.CredentialSource
		wantWarn    bool
	}{
		{
			name:    "a complete SSO profile flips",
			config:  defaultSSOSessionConfig,
			wantSSO: true,
			wantSources: []aws.CredentialSource{aws.CredentialSourceProfileSSOLegacy,
				aws.CredentialSourceSSOLegacy, aws.CredentialSourceProfileSSO},
			wantWarn: true,
		},
		{
			name:        "a role_arn in the config file does not flip",
			config:      withDefault(defaultSSOSessionConfig, roleARN),
			wantSources: []aws.CredentialSource{aws.CredentialSourceProfile, aws.CredentialSourceSTSAssumeRole},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			isolateAWSEnv(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			require.NoError(t, os.Unsetenv("AWS_CONFIG_FILE"))
			require.NoError(t, os.Unsetenv("AWS_SHARED_CREDENTIALS_FILE"))
			require.NotEqual(t, filepath.Join(home, ".aws", "config"), config.DefaultSharedConfigFiles[0],
				"HOME must differ from the package-init HOME")
			require.NoError(t, os.MkdirAll(filepath.Join(home, ".aws"), 0o700))
			writeFile(t, filepath.Join(home, ".aws", "config"), tc.config)
			writeFile(t, filepath.Join(home, ".aws", "credentials"), "[default]\n"+staticKeys)

			r := loadConfig(t)
			require.NoError(t, r.err)
			if tc.wantWarn {
				assert.Equal(t, 1, strings.Count(r.stderr, preferSSOWarning("default")), "stderr=%q", r.stderr)
			} else {
				assert.Empty(t, r.stderr)
			}
			creds, ok := r.cfg.Credentials.(*aws.CredentialsCache)
			require.True(t, ok, "credentials must be a *aws.CredentialsCache, got %T", r.cfg.Credentials)
			assert.Equal(t, tc.wantSSO, creds.IsCredentialsProvider((*ssocreds.Provider)(nil)))
			assert.Equal(t, tc.wantSources, creds.ProviderSources())
		})
	}
}
