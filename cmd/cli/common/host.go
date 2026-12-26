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

package common

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
	"github.com/NVIDIA/holodeck/pkg/sshutil"
)

// ClusterNodes returns the nodes env's cluster status records, as
// ProvisionCluster takes them. A node without a public IP is reached through
// SSM port forwarding to its instance, in the region the environment was
// created in (aws.Region).
func ClusterNodes(env *v1alpha1.Environment) []provisioner.NodeInfo {
	if env.Status.Cluster == nil {
		return nil
	}
	region := aws.Region(*env)
	nodes := make([]provisioner.NodeInfo, 0, len(env.Status.Cluster.Nodes))
	for _, node := range env.Status.Cluster.Nodes {
		info := provisioner.NodeInfo{
			Name:        node.Name,
			PublicIP:    node.PublicIP,
			PrivateIP:   node.PrivateIP,
			Role:        node.Role,
			SSHUsername: node.SSHUsername,
			InstanceID:  node.InstanceID,
		}
		if node.PublicIP == "" && node.InstanceID != "" {
			info.Transport = &provisioner.SSMTransport{
				InstanceID: node.InstanceID,
				Region:     region,
			}
		}
		nodes = append(nodes, info)
	}
	return nodes
}

// GetHostURL resolves the SSH-reachable host URL for an environment.
// If nodeName is set, it looks for that specific node.
// If preferControlPlane is true and no nodeName is set, it prefers a control-plane node.
// Falls back to the first available node, then single-node properties.
func GetHostURL(env *v1alpha1.Environment, nodeName string, preferControlPlane bool) (string, error) {
	// For multinode clusters, find the appropriate node
	if env.Spec.Cluster != nil && env.Status.Cluster != nil && len(env.Status.Cluster.Nodes) > 0 {
		if nodeName != "" {
			for _, node := range env.Status.Cluster.Nodes {
				if node.Name == nodeName {
					return node.PublicIP, nil
				}
			}
			return "", fmt.Errorf("node %q not found in cluster", nodeName)
		}

		if preferControlPlane {
			for _, node := range env.Status.Cluster.Nodes {
				if node.Role == "control-plane" {
					return node.PublicIP, nil
				}
			}
		}

		// Fallback to first node
		return env.Status.Cluster.Nodes[0].PublicIP, nil
	}

	// Single node - get from properties
	switch env.Spec.Provider {
	case v1alpha1.ProviderAWS:
		for _, p := range env.Status.Properties {
			if p.Name == aws.PublicDnsName {
				return p.Value, nil
			}
		}
	case v1alpha1.ProviderSSH:
		return env.Spec.HostUrl, nil
	case v1alpha1.ProviderEKS:
		// The nodes of an eks environment are managed node groups that
		// take no SSH; the commands that need a host reject eks first.
		return "", errors.New("provider eks has no SSH host")
	}

	return "", fmt.Errorf("unable to determine host URL")
}

// ConnectSSH establishes an SSH connection with retries. cfg is the
// environment's sshConfig and may be nil; DialSSH applies it.
// The CLI keeps its historical 3x2s/30s-handshake envelope via an explicit
// RetryPolicy — the Dialer's own default (20x1s/15s) is provisioner-tier,
// not appropriate for a user-facing command that must fail fast.
func ConnectSSH(log *logger.FunLogger, keyPath, userName, hostUrl string, cfg *v1alpha1.SSHConfig) (*ssh.Client, error) {
	return DialSSH(&sshutil.Dialer{
		Auth:     sshutil.AuthConfig{User: userName, KeyPath: keyPath},
		Retry:    sshutil.RetryPolicy{MaxAttempts: 3, Delay: 2 * time.Second},
		Timeouts: sshutil.TimeoutConfig{Handshake: 30 * time.Second},
		Log:      log,
	}, hostUrl, cfg)
}

// DialSSH dials hostUrl as the provisioner does for cfg, the environment's
// sshConfig, which may be nil. It refuses an invalid cfg, applies the
// knownHostsPolicy cfg requests (accept-new by default, which records unknown
// hosts; strict, which rejects them; or off) and dials through the bastion cfg
// names, checking both hops against holodeck's known_hosts. d supplies the
// credentials, the retry envelope and the timeouts. The bastion hop makes one
// attempt per attempt of d, with d's timeouts, so d's envelope bounds the
// whole dial.
func DialSSH(d *sshutil.Dialer, hostUrl string, cfg *v1alpha1.SSHConfig) (*ssh.Client, error) {
	// An invalid knownHostsPolicy would otherwise fall back to accept-new.
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid sshConfig: %w", err)
	}
	target := *d
	target.HostKey = provisioner.HostKeyPolicy(cfg)
	bt := provisioner.NewBastionTransport(hostUrl, d.Auth.KeyPath, d.Auth.User, cfg, d.Log)
	if bt == nil {
		return target.Dial(context.Background(), hostUrl, nil) //nolint:contextcheck // CLI action boundary; no ctx to thread yet
	}
	// The outer retry loop dials the bastion again after a failed hop, so the
	// hop makes one attempt each time and the outer envelope still bounds it.
	bt.Dialer.Retry = sshutil.RetryPolicy{MaxAttempts: 1}
	bt.Dialer.Timeouts = d.Timeouts
	client, err := target.Dial(context.Background(), hostUrl, bt) //nolint:contextcheck // CLI action boundary; no ctx to thread yet
	if err != nil {
		_ = bt.Close()
		return nil, err
	}
	// The bastion connection carries the target connection: close it when
	// the target connection ends.
	go func() {
		_ = client.Wait()
		_ = bt.Close()
	}()
	return client, nil
}
