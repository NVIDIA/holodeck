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

package utils

import (
	"errors"
	"fmt"
	"io"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
)

// kubeConfig is a minimal representation for server URL rewriting.
type kubeConfig struct {
	APIVersion     string                   `json:"apiVersion"`
	Kind           string                   `json:"kind"`
	Clusters       []kubeConfigClusterEntry `json:"clusters"`
	Contexts       []any                    `json:"contexts"`
	CurrentContext string                   `json:"current-context"`
	Users          []any                    `json:"users"`
}

type kubeConfigClusterEntry struct {
	Name    string            `json:"name"`
	Cluster kubeConfigCluster `json:"cluster"`
}

type kubeConfigCluster struct {
	Server                   string `json:"server"`
	CertificateAuthorityData string `json:"certificate-authority-data,omitempty"`
}

// Errors of ApplyRemoteAccess, so callers and tests can distinguish
// failure modes via errors.Is without string matching.
var (
	// ErrRewriteFailed wraps every error ApplyRemoteAccess returns.
	ErrRewriteFailed = errors.New("kubeconfig server URL rewrite failed")
	// ErrChownFailed was returned when ApplyRemoteAccess could not give
	// the kubeconfig to the owner of its directory.
	//
	// Deprecated: ApplyRemoteAccess no longer changes the owner of the
	// kubeconfig, and nothing returns ErrChownFailed.
	ErrChownFailed = errors.New("kubeconfig chown failed")
)

// ApplyRemoteAccess rewrites the kubeconfig server URL to a publicly
// reachable endpoint. No-op when Spec.Kubernetes.RemoteAccess is false.
//
// The rewritten kubeconfig replaces the file at path as WriteKubeconfigFile
// does, a new regular file, mode 0600, owned by the calling user whoever
// owns the directory, so a failed rewrite leaves the file as it was. A
// failure returns an error wrapping ErrRewriteFailed.
//
// Deprecated: GetKubeConfig sets the server before it writes the
// kubeconfig. ApplyRemoteAccess reads the file back, which fails for
// standard output redirected to a file on macOS: /dev/stdout opens there
// as a copy of the descriptor, which the shell opened only for writing.
func ApplyRemoteAccess(cfg *v1alpha1.Environment, hostUrl, path string) error {
	if !cfg.Spec.Kubernetes.RemoteAccess {
		return nil
	}
	if hostUrl == "" {
		return fmt.Errorf("ApplyRemoteAccess: hostUrl is empty")
	}
	if err := rewriteKubeConfig(path, remoteServerURL(hostUrl)); err != nil {
		return fmt.Errorf("%w: %w", ErrRewriteFailed, err)
	}
	return nil
}

// RewriteKubeConfigServer rewrites the server URL in a kubeconfig file.
// If serverURL is empty, this is a no-op. The file must be a regular file
// with one link; the rewritten file replaces it as WriteKubeconfigFile
// does, mode 0600.
func RewriteKubeConfigServer(path string, serverURL string) error {
	if serverURL == "" {
		return nil
	}
	return rewriteKubeConfig(path, serverURL)
}

// remoteServerURL is the server a kubeconfig with remote access names: the
// API server port of host.
func remoteServerURL(host string) string {
	return fmt.Sprintf("https://%s:6443", host)
}

// rewriteKubeConfig sets the server of every cluster in the kubeconfig at
// path to serverURL.
func rewriteKubeConfig(path, serverURL string) error {
	d, err := openKubeconfigDir(path)
	if err != nil {
		return fmt.Errorf("reading kubeconfig: %w", err)
	}
	defer d.close()

	data, err := d.read()
	if err != nil {
		return fmt.Errorf("reading kubeconfig: %w", err)
	}

	out, err := setServer(data, serverURL)
	if err != nil {
		return err
	}

	if err := d.replace(out); err != nil {
		return fmt.Errorf("writing kubeconfig: %w", err)
	}

	return nil
}

// setServer returns the kubeconfig data with the server of every cluster
// set to serverURL.
func setServer(data []byte, serverURL string) ([]byte, error) {
	var cfg kubeConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing kubeconfig: %w", err)
	}

	for i := range cfg.Clusters {
		cfg.Clusters[i].Cluster.Server = serverURL
	}

	out, err := yaml.Marshal(&cfg)
	if err != nil {
		return nil, fmt.Errorf("marshaling kubeconfig: %w", err)
	}
	return out, nil
}

// GetKubeConfig downloads the kubeconfig file from the remote host and
// writes it to dest with WriteKubeconfigFile: a new regular file, mode
// 0600, owned by the calling user, that replaces whatever dest named.
//
// With Spec.Kubernetes.RemoteAccess, the server of every cluster is set to
// https://<hostUrl>:6443 before the file is written, so dest is written
// once and never read back; a kubeconfig that cannot be rewritten fails
// with an error wrapping ErrRewriteFailed, and nothing is written.
func GetKubeConfig(log *logger.FunLogger, cfg *v1alpha1.Environment, hostUrl string, dest string) error {
	remoteFilePath := "${HOME}/.kube/config"

	// Create a new ssh session
	p, err := provisioner.New(log, cfg.Spec.PrivateKey, cfg.Spec.Username, hostUrl,
		provisioner.WithSSHConfig(cfg.Spec.SSHConfig))
	if err != nil {
		return err
	}
	defer func() { _ = p.Client.Close() }()

	session, err := p.Client.NewSession()
	if err != nil {
		return fmt.Errorf("error creating session: %w", err)
	}
	defer func() { _ = session.Close() }()

	// Set up a pipe to receive the remote file content
	remoteFile, err := session.StdoutPipe()
	if err != nil {
		return fmt.Errorf("error creating remote file pipe: %w", err)
	}

	// Start the remote command to read the file content
	err = session.Start(fmt.Sprintf("/usr/bin/cat  %s", remoteFilePath))
	if err != nil {
		return fmt.Errorf("error starting remote command: %w", err)
	}

	data, err := io.ReadAll(remoteFile)
	if err != nil {
		return fmt.Errorf("error copying remote file to local: %w", err)
	}

	// Wait for the remote command to finish
	err = session.Wait()
	if err != nil {
		return fmt.Errorf("error waiting for remote command: %w", err)
	}

	if cfg.Spec.Kubernetes.RemoteAccess {
		if data, err = setServer(data, remoteServerURL(hostUrl)); err != nil {
			return fmt.Errorf("%w: %w", ErrRewriteFailed, err)
		}
	}

	// Write the file only once the whole kubeconfig arrived, without
	// following a link at dest or at its directory.
	if err := WriteKubeconfigFile(dest, data); err != nil {
		return fmt.Errorf("error writing local file %s: %w", dest, err)
	}

	log.Info(fmt.Sprintf("Kubeconfig saved to %s\n", dest))

	return nil
}
