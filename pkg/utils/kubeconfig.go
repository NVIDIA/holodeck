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

// Errors returned by ApplyRemoteAccess so callers and tests can
// distinguish failure modes via errors.Is without string matching.
var (
	ErrRewriteFailed = errors.New("kubeconfig server URL rewrite failed")
	ErrChownFailed   = errors.New("kubeconfig chown failed")
)

// ApplyRemoteAccess rewrites the kubeconfig server URL to a publicly
// reachable endpoint and, when the calling user does not own the
// kubeconfig's directory, gives the file to the directory's owner, as in
// the bind-mounted workspace of the GitHub Action. No-op when
// Spec.Kubernetes.RemoteAccess is false.
//
// The rewritten kubeconfig replaces the file at path in one rename, owner
// and all, so a failed rewrite or chown leaves the file as it was. It
// returns an error wrapping ErrChownFailed when the chown fails, and one
// wrapping ErrRewriteFailed for any other failure.
func ApplyRemoteAccess(cfg *v1alpha1.Environment, hostUrl, path string) error {
	if !cfg.Spec.Kubernetes.RemoteAccess {
		return nil
	}
	if hostUrl == "" {
		return fmt.Errorf("ApplyRemoteAccess: hostUrl is empty")
	}
	serverURL := fmt.Sprintf("https://%s:6443", hostUrl)
	if err := rewriteKubeConfig(path, serverURL, true); err != nil {
		if errors.Is(err, ErrChownFailed) {
			return err
		}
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
	return rewriteKubeConfig(path, serverURL, false)
}

// rewriteKubeConfig sets the server of every cluster in the kubeconfig at
// path to serverURL. With toDirOwner it gives the new file to the owner of
// its directory when the calling user does not own that directory.
func rewriteKubeConfig(path, serverURL string, toDirOwner bool) error {
	d, err := openKubeconfigDir(path)
	if err != nil {
		return fmt.Errorf("reading kubeconfig: %w", err)
	}
	defer d.close()

	data, err := d.read()
	if err != nil {
		return fmt.Errorf("reading kubeconfig: %w", err)
	}

	var cfg kubeConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parsing kubeconfig: %w", err)
	}

	for i := range cfg.Clusters {
		cfg.Clusters[i].Cluster.Server = serverURL
	}

	out, err := yaml.Marshal(&cfg)
	if err != nil {
		return fmt.Errorf("marshaling kubeconfig: %w", err)
	}

	var owner *fileOwner
	if toDirOwner {
		o, ok, err := d.owner()
		if err != nil {
			return fmt.Errorf("%w: stat directory of %q: %w", ErrChownFailed, path, err)
		}
		if ok {
			owner = &o
		}
	}
	if err := d.replace(out, owner); err != nil {
		if errors.Is(err, ErrChownFailed) {
			return err
		}
		return fmt.Errorf("writing kubeconfig: %w", err)
	}

	return nil
}

// GetKubeConfig downloads the kubeconfig file from the remote host and
// writes it to dest with WriteKubeconfigFile: a new regular file, mode
// 0600, owned by the calling user, that replaces whatever dest named.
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

	// Write the file only once the whole kubeconfig arrived, without
	// following a link at dest or at its directory.
	if err := WriteKubeconfigFile(dest, data); err != nil {
		return fmt.Errorf("error writing local file %s: %w", dest, err)
	}

	log.Info(fmt.Sprintf("Kubeconfig saved to %s\n", dest))

	return nil
}
