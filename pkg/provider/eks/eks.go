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

// Package eks provisions Holodeck environments on Amazon EKS: a VPC with two
// public subnets, the cluster and node IAM roles, an EKS control plane and its
// managed node groups. Every ID it creates is recorded in status.eks of the
// cache file, and delete and the create rollback tear down by those IDs
// through pkg/cleanup.
package eks

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provider"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/utils"
)

const (
	// Name is the provider name.
	Name = "eks"
	// RolePath is the IAM path of the cluster and node roles.
	RolePath = "/holodeck/"
	// TagCluster names the cluster an IAM role belongs to.
	TagCluster = "holodeck.nvidia.com/cluster"
	// TagRegion names the region of the cluster an IAM role belongs to.
	TagRegion = "holodeck.nvidia.com/region"
	// WaitTimeout bounds each wait for a cluster or node group to become
	// active or to be deleted.
	WaitTimeout = 30 * time.Minute

	// maxRoleNameLength is the IAM limit on a role name.
	maxRoleNameLength = 64
)

// Provider creates and deletes one eks environment.
type Provider struct {
	log       *logger.FunLogger
	env       *v1alpha1.Environment
	cacheFile string
	// clusterName names the cluster and, through ClusterRoleName and
	// NodeRoleName, its roles.
	clusterName string
	// region is where the clients act: spec.eks.region, or on delete the
	// status.eks.region the cache records.
	region string
	// clusterRoleARN and nodeRoleARN are the ARNs CreateRole returned for
	// the two roles; CreateCluster and CreateNodegroup pass them.
	clusterRoleARN string
	nodeRoleARN    string

	eks    internalaws.EKSClient
	iam    internalaws.IAMClient
	ec2    internalaws.EC2Client
	elbv2  internalaws.ELBv2Client
	elb    internalaws.ELBClient
	quotas internalaws.ServiceQuotasClient
	// tokenSource makes the bearer token for the cluster's Kubernetes API.
	// Unless injected, ensureClients builds it from the loaded AWS config.
	tokenSource TokenSource

	// kubeconfigPath, when not empty, is where Create writes the kubeconfig.
	kubeconfigPath string

	// callerCIDR returns the caller's public IP as a /32.
	callerCIDR func() (string, error)
	// sleep waits between retries and polls; it returns ctx's error when
	// ctx ends first.
	sleep func(ctx context.Context, d time.Duration) error
	// waiterDelay, when positive, is the fixed delay between the polls of
	// the EKS waiters; zero keeps the SDK defaults.
	waiterDelay time.Duration
	// now is the clock that bounds retries and polls.
	now func() time.Time

	clientsOnce sync.Once
	clientsErr  error
}

var _ provider.Provider = (*Provider)(nil)

// Option configures a Provider.
type Option func(*Provider)

// WithEKSClient sets the EKS client; tests inject a fake.
func WithEKSClient(c internalaws.EKSClient) Option { return func(p *Provider) { p.eks = c } }

// WithIAMClient sets the IAM client; tests inject a fake.
func WithIAMClient(c internalaws.IAMClient) Option { return func(p *Provider) { p.iam = c } }

// WithEC2Client sets the EC2 client; tests inject a fake.
func WithEC2Client(c internalaws.EC2Client) Option { return func(p *Provider) { p.ec2 = c } }

// WithELBv2Client sets the ELBv2 client; tests inject a fake.
func WithELBv2Client(c internalaws.ELBv2Client) Option { return func(p *Provider) { p.elbv2 = c } }

// WithELBClient sets the Classic Load Balancer client; tests inject a fake.
func WithELBClient(c internalaws.ELBClient) Option { return func(p *Provider) { p.elb = c } }

// WithServiceQuotasClient sets the Service Quotas client; tests inject a
// fake.
func WithServiceQuotasClient(c internalaws.ServiceQuotasClient) Option {
	return func(p *Provider) { p.quotas = c }
}

// WithTokenSource sets the source of the bearer token for the cluster's
// Kubernetes API; the default presigns an STS GetCallerIdentity URL with the
// provider's AWS config (newSTSTokenSource).
func WithTokenSource(ts TokenSource) Option { return func(p *Provider) { p.tokenSource = ts } }

// WithKubeconfigPath makes Create write the cluster's kubeconfig to path once
// the cluster is ready; an empty path writes none.
func WithKubeconfigPath(path string) Option { return func(p *Provider) { p.kubeconfigPath = path } }

// WithCallerCIDR replaces the lookup of the caller's public IP (/32) that
// goes on the API endpoint allowlist; the default is utils.GetIPAddress.
func WithCallerCIDR(fn func() (string, error)) Option { return func(p *Provider) { p.callerCIDR = fn } }

// WithClusterName sets the cluster name, which also names the IAM roles; the
// default is the environment name.
func WithClusterName(name string) Option { return func(p *Provider) { p.clusterName = name } }

// WithSleep replaces the wait between retries and polls. fn cannot see the
// context: the wait ends when fn returns, with the context's error if the
// context has ended by then. The default waits on a timer and returns the
// context's error as soon as the context ends (sleepContext).
func WithSleep(fn func(time.Duration)) Option {
	return func(p *Provider) {
		p.sleep = func(ctx context.Context, d time.Duration) error {
			fn(d)
			return ctx.Err()
		}
	}
}

// WithWaiterDelay sets both the minimum and the maximum delay between the
// polls of the EKS waiters; zero keeps the SDK defaults.
func WithWaiterDelay(d time.Duration) Option { return func(p *Provider) { p.waiterDelay = d } }

// WithClock replaces the clock that bounds retries and polls; the default is
// time.Now.
func WithClock(now func() time.Time) Option { return func(p *Provider) { p.now = now } }

// New returns a provider for env that keeps its cache in cacheFile. It makes
// no AWS call, loads no AWS config and does not look up the caller's IP: the
// clients are built on the first API call, so Status needs no credentials.
func New(log *logger.FunLogger, env v1alpha1.Environment, cacheFile string, opts ...Option) (*Provider, error) {
	if env.Spec.EKS == nil {
		return nil, errors.New("eks provider: spec.eks is required")
	}
	p := &Provider{
		log:         log,
		env:         env.DeepCopy(),
		cacheFile:   cacheFile,
		clusterName: env.Name,
		region:      env.Spec.EKS.Region,
		callerCIDR:  utils.GetIPAddress,
		sleep:       sleepContext,
		now:         time.Now,
	}
	for _, opt := range opts {
		opt(p)
	}
	for _, role := range []string{ClusterRoleName(p.clusterName), NodeRoleName(p.clusterName)} {
		if n := len(role); n > maxRoleNameLength {
			return nil, fmt.Errorf("eks provider: IAM role name %q is %d characters; the limit is %d",
				role, n, maxRoleNameLength)
		}
	}
	return p, nil
}

// sleepContext waits for d, or returns ctx's error if ctx ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return Name }

// Status returns the conditions in the cache file. It reads the cache only,
// so it needs no credentials.
func (p *Provider) Status() ([]metav1.Condition, error) {
	return envcache.ReadConditions(p.cacheFile)
}

// UpdateResourcesTags is not supported: an eks environment's resources are
// tagged when they are created.
func (p *Provider) UpdateResourcesTags(map[string]string, ...string) error {
	return errors.New("UpdateResourcesTags is not supported for provider eks")
}

// ClusterRoleName returns the name of the cluster's IAM role.
func ClusterRoleName(cluster string) string { return cluster + "-eks-cluster" }

// NodeRoleName returns the name of the cluster's node IAM role.
func NodeRoleName(cluster string) string { return cluster + "-eks-node" }

// ensureClients builds the clients and the token source that were not
// injected, in p.region, from one internalaws.LoadConfig. It loads the
// config at most once and only when a client or the token source is
// missing: a token source that was not injected is built from that config,
// so it is never left without one. Every API path calls it before its first
// AWS call.
func (p *Provider) ensureClients(ctx context.Context) error {
	p.clientsOnce.Do(func() {
		if p.eks != nil && p.iam != nil && p.ec2 != nil && p.elbv2 != nil && p.elb != nil && p.quotas != nil &&
			p.tokenSource != nil {
			return
		}
		cfg, err := internalaws.LoadConfig(ctx, p.log, p.region)
		if err != nil {
			p.clientsErr = fmt.Errorf("load aws config for region %s: %w", p.region, err)
			return
		}
		if p.eks == nil {
			p.eks = awseks.NewFromConfig(cfg)
		}
		if p.iam == nil {
			p.iam = iam.NewFromConfig(cfg)
		}
		if p.ec2 == nil {
			p.ec2 = ec2.NewFromConfig(cfg)
		}
		if p.elbv2 == nil {
			p.elbv2 = elasticloadbalancingv2.NewFromConfig(cfg)
		}
		if p.elb == nil {
			p.elb = elasticloadbalancing.NewFromConfig(cfg)
		}
		if p.quotas == nil {
			p.quotas = servicequotas.NewFromConfig(cfg)
		}
		if p.tokenSource == nil {
			p.tokenSource = newSTSTokenSource(sts.NewFromConfig(cfg))
		}
	})
	return p.clientsErr
}

// standardTags returns the standard Holodeck tags of this environment.
func (p *Provider) standardTags() []internalaws.Tag {
	return internalaws.StandardTags(p.env.Name)
}
