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
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/jyaml"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// cleanup deletes the environment the cache file records, then the
// kubeconfig and the SSH key. Without a cache file nothing was created, so
// it returns nil.
func (r *runner) cleanup() error {
	r.log.Info("Running Cleanup function")

	// Read the config file
	configFile, err := r.configPath()
	if err != nil {
		return err
	}
	cfg, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](configFile)
	if err != nil {
		return fmt.Errorf("error reading config file: %w", err)
	}

	// Set env name
	setCfgName(&cfg)

	// check if cache exists
	if _, err := os.Stat(r.cacheFile()); errors.Is(err, fs.ErrNotExist) {
		r.log.Info("Cache file %s does not exist, nothing to delete", r.cacheFile())
		return nil
	} else if err != nil {
		return fmt.Errorf("error reading cache file: %w", err)
	}

	provider, err := r.newProvider(&cfg)
	if err != nil {
		return fmt.Errorf("failed to create provider: %w", err)
	}

	if err := provider.Delete(); err != nil {
		return fmt.Errorf("failed to delete environment: %w", err)
	}

	// Delete the cache kubeconfig and ssh key
	// if kubeconfig exists, delete it
	if _, err := os.Stat(r.kubeconfig()); err == nil {
		if err := os.Remove(r.kubeconfig()); err != nil {
			r.log.Error(fmt.Errorf("error deleting kubeconfig: %w", err))
		}
	}

	if _, err := os.Stat(r.sshKeyFile()); err == nil {
		if err := os.Remove(r.sshKeyFile()); err != nil {
			r.log.Error(fmt.Errorf("error deleting ssh key: %w", err))
		}
	}

	r.log.Info("Successfully deleted environment %s\n", cfg.Name)

	return nil
}

func (r *runner) isTerminated() (bool, error) {
	r.log.Info("Checking for Terminated condition")

	// Read the config file
	configFile, err := r.configPath()
	if err != nil {
		return false, err
	}
	cfg, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](configFile)
	if err != nil {
		return false, fmt.Errorf("error reading config file: %w", err)
	}

	provider, err := r.newProvider(&cfg)
	if err != nil {
		return false, fmt.Errorf("failed to create provider: %w", err)
	}

	status, err := provider.Status()
	if err != nil {
		return false, fmt.Errorf("failed to get status: %w", err)
	}

	for _, s := range status {
		if s.Type == v1alpha1.ConditionTerminated {
			return s.Status == metav1.ConditionTrue, nil
		}
	}

	return false, nil
}
