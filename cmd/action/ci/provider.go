/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

package ci

import (
	"fmt"
	"os"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provider"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
)

func (r *runner) newProvider(cfg *v1alpha1.Environment) (provider.Provider, error) {
	var provider provider.Provider
	var err error

	switch cfg.Spec.Provider {
	case v1alpha1.ProviderAWS:
		provider, err = r.newAwsProvider(cfg)
		if err != nil {
			return nil, err
		}
	case v1alpha1.ProviderEKS:
		provider, err = r.newEKSProvider(cfg)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("provider %s not supported", cfg.Spec.Provider)
	}

	return provider, nil
}

// makeCacheDir creates the cache directory unless it exists.
func (r *runner) makeCacheDir() error {
	if _, err := os.Stat(r.cacheDir()); os.IsNotExist(err) {
		err := os.Mkdir(r.cacheDir(), 0750)
		if err != nil {
			r.log.Error(fmt.Errorf("error creating cache directory: %w", err))
			return err
		}
	}
	return nil
}

func (r *runner) newAwsProvider(cfg *v1alpha1.Environment) (*aws.Provider, error) {
	// Create cachedir directory
	if err := r.makeCacheDir(); err != nil {
		return nil, err
	}

	// Set env name
	setCfgName(cfg)

	a, err := aws.New(r.log, *cfg, r.cacheFile())
	if err != nil {
		return nil, err
	}

	return a, nil
}

// newEKSProvider returns an eks provider that keeps its cache in the cache
// file and writes the kubeconfig to the workspace on create. It does not
// draw a new name: create names the cluster after cfg.Name, and delete
// finds every resource by the names in the cache's status.eks.
func (r *runner) newEKSProvider(cfg *v1alpha1.Environment) (*eks.Provider, error) {
	// Before the provider: the post step must find the directory even when
	// the main step failed to build the provider.
	if err := r.makeCacheDir(); err != nil {
		return nil, err
	}

	opts := append([]eks.Option{eks.WithKubeconfigPath(r.kubeconfig())}, r.eksOpts...)
	return eks.New(r.log, *cfg, r.cacheFile(), opts...)
}

// look for file holodeck_ssh_key in GITHUB_WORKSPACE/holodeck_ssh_key
// if file not found, look for env var envKey
// if env var not found, return error
func (r *runner) getSSHKeyFile(envKey string) error {
	if _, err := os.Stat(r.holodeckSSHKeyFile()); os.IsNotExist(err) {
		// look for env var set KEY
		envSshKey := os.Getenv(envKey)
		if envSshKey == "" {
			r.log.Error(fmt.Errorf("ssh key not provided"))
			return fmt.Errorf("ssh key not provided")
		}
		err := os.WriteFile(r.sshKeyFile(), []byte(envSshKey), 0600) //nolint:gosec // G703: the path is <workspace>/.cache/key, no input names it
		if err != nil {
			r.log.Error(fmt.Errorf("error writing ssh key to file: %w", err))
			return err
		}
	} else {
		// copy file to sshKeyFile
		err := os.Rename(r.holodeckSSHKeyFile(), r.sshKeyFile())
		if err != nil {
			r.log.Error(fmt.Errorf("error copying ssh key file: %w", err))
			return err
		}
	}

	return nil
}
