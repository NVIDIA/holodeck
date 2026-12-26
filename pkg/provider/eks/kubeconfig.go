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

package eks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aws/aws-sdk-go-v2/aws"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/utils"
)

// execAPIVersion is the client.authentication.k8s.io version of the exec
// plugin stanza; `aws eks get-token` answers in it.
const execAPIVersion = "client.authentication.k8s.io/v1beta1"

// clusterAccess is how to reach a cluster's Kubernetes API: its endpoint
// and its CA, base64 PEM as DescribeCluster reports it.
type clusterAccess struct {
	endpoint string
	caData   string
}

// describeAccess returns the endpoint and CA of cluster from one
// DescribeCluster.
func (p *Provider) describeAccess(ctx context.Context, cluster string) (clusterAccess, error) {
	out, err := p.eks.DescribeCluster(ctx, &awseks.DescribeClusterInput{Name: aws.String(cluster)})
	if err != nil {
		return clusterAccess{}, fmt.Errorf("describe cluster %s: %w", cluster, err)
	}
	access := clusterAccess{endpoint: aws.ToString(out.Cluster.Endpoint)}
	if ca := out.Cluster.CertificateAuthority; ca != nil {
		access.caData = aws.ToString(ca.Data)
	}
	if access.endpoint == "" || access.caData == "" {
		return clusterAccess{}, fmt.Errorf("cluster %s reports no API endpoint or certificate authority", cluster)
	}
	return access, nil
}

// WriteKubeconfig writes the kubeconfig of the cluster the cache records to
// path. The cluster name and region come from the cache's status.eks, never
// from the environment the provider was built with (the Action's post step
// draws a new name) or from AWS_REGION; the endpoint and CA come from one
// DescribeCluster. The file is a new regular file, mode 0600, in a 0750
// directory; see utils.WriteKubeconfigFile.
func (p *Provider) WriteKubeconfig(path string) error {
	ctx := context.Background()
	env, err := envcache.Read(p.cacheFile)
	if err != nil {
		return fmt.Errorf("write kubeconfig: %w", err)
	}
	st := env.Status.EKS
	if st == nil || st.ClusterName == "" || st.Region == "" {
		return fmt.Errorf("write kubeconfig: %s records no status.eks.clusterName or status.eks.region", p.cacheFile)
	}

	p.region = st.Region
	if err := p.ensureClients(ctx); err != nil {
		return fmt.Errorf("write kubeconfig for cluster %s: %w", st.ClusterName, err)
	}
	return p.writeKubeconfig(ctx, path, st.ClusterName, st.Region)
}

// writeKubeconfig writes the kubeconfig of cluster in region to path.
func (p *Provider) writeKubeconfig(ctx context.Context, path, cluster, region string) error {
	if err := p.writeKubeconfigFile(ctx, path, cluster, region); err != nil {
		return fmt.Errorf("write kubeconfig for cluster %s: %w", cluster, err)
	}
	p.log.Info("Wrote the kubeconfig of EKS cluster %s to %s", cluster, path)
	return nil
}

func (p *Provider) writeKubeconfigFile(ctx context.Context, path, cluster, region string) error {
	access, err := p.describeAccess(ctx, cluster)
	if err != nil {
		return err
	}
	data, err := yaml.Marshal(newKubeconfig(cluster, region, access, os.Getenv("AWS_PROFILE")))
	if err != nil {
		return fmt.Errorf("marshal kubeconfig: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("create kubeconfig directory: %w", err)
	}
	// A new file replaces whatever path named, a symbolic link included,
	// without following a link at path or at its directory.
	if err := utils.WriteKubeconfigFile(path, data); err != nil {
		return fmt.Errorf("write file: %w", err)
	}
	return nil
}

// newKubeconfig returns the kubeconfig of cluster: one cluster, user and
// context, all named after the cluster. The user authenticates with the
// `aws eks get-token` exec plugin, as eksctl's kubeconfig does, in region;
// a non-empty profile is passed to it as AWS_PROFILE, so kubectl uses the
// same AWS profile as the create.
func newKubeconfig(cluster, region string, access clusterAccess, profile string) kubeconfig {
	exec := execConfig{
		APIVersion: execAPIVersion,
		Command:    "aws",
		Args:       []string{"eks", "get-token", "--output", "json", "--cluster-name", cluster, "--region", region},
	}
	if profile != "" {
		exec.Env = []execEnvVar{{Name: "AWS_PROFILE", Value: profile}}
	}
	return kubeconfig{
		APIVersion:     "v1",
		Kind:           "Config",
		CurrentContext: cluster,
		Clusters: []namedCluster{{
			Name:    cluster,
			Cluster: kubeCluster{Server: access.endpoint, CertificateAuthorityData: access.caData},
		}},
		Contexts: []namedContext{{Name: cluster, Context: kubeContext{Cluster: cluster, User: cluster}}},
		Users:    []namedUser{{Name: cluster, User: kubeUser{Exec: exec}}},
	}
}

// kubeconfig is the subset of a kubeconfig file (clientcmd's v1 Config) that
// Holodeck writes.
type kubeconfig struct {
	APIVersion     string         `json:"apiVersion"`
	Kind           string         `json:"kind"`
	CurrentContext string         `json:"current-context"`
	Clusters       []namedCluster `json:"clusters"`
	Contexts       []namedContext `json:"contexts"`
	Users          []namedUser    `json:"users"`
}

type namedCluster struct {
	Name    string      `json:"name"`
	Cluster kubeCluster `json:"cluster"`
}

type kubeCluster struct {
	Server                   string `json:"server"`
	CertificateAuthorityData string `json:"certificate-authority-data"`
}

type namedContext struct {
	Name    string      `json:"name"`
	Context kubeContext `json:"context"`
}

type kubeContext struct {
	Cluster string `json:"cluster"`
	User    string `json:"user"`
}

type namedUser struct {
	Name string   `json:"name"`
	User kubeUser `json:"user"`
}

type kubeUser struct {
	Exec execConfig `json:"exec"`
}

type execConfig struct {
	APIVersion string       `json:"apiVersion"`
	Command    string       `json:"command"`
	Args       []string     `json:"args"`
	Env        []execEnvVar `json:"env,omitempty"`
}

type execEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
