/*
 * Copyright (c) 2023, NVIDIA CORPORATION.  All rights reserved.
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
	"context"
	"os"
	"time"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/ami"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/utils"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

const (
	// Name of this builder provider
	Name                             = "aws"
	VpcID                     string = "vpc-id"
	SubnetID                  string = "subnet-id"
	InternetGwID              string = "internet-gateway-id"
	InternetGatewayAttachment string = "internet-gateway-attachment-vpc-id"
	RouteTable                string = "route-table-id"
	SecurityGroupID           string = "security-group-id"
	InstanceID                string = "instance-id"
	PublicDnsName             string = "public-dns-name"
	AvailabilityZone          string = "availability-zone"

	// Cluster networking cache keys
	PublicSubnetID        string = "public-subnet-id"
	NatGatewayID          string = "nat-gateway-id"
	PrivateRouteTable     string = "private-route-table-id"
	PublicRouteTable      string = "public-route-table-id"
	CPSecurityGroupID     string = "cp-security-group-id"
	WorkerSecurityGroupID string = "worker-security-group-id"
	EIPAllocationID       string = "eip-allocation-id"
	IAMInstanceProfileArn string = "iam-instance-profile-arn"
	// TargetGroupArn records the target group of an HA cluster's load
	// balancer.
	TargetGroupArn string = "target-group-arn"
)

// Status properties that record where an environment lives. Create writes
// them before it makes any resource, and Delete acts only in that region
// and account.
const (
	// RegionName records the region the provider acted in.
	RegionName string = "region"
	// AccountID records the AWS account of the credentials Create used.
	AccountID string = "account-id"
)

var (
	description string = "Holodeck managed AWS Cloud Provider"
)

var (
	yes        = true
	no         = false
	tcp string = "tcp"

	k8s443        int32 = 443
	k8s6443       int32 = 6443
	minMaxCount   int32 = 1
	storageSizeGB int32 = 64
)

type AWS struct {
	Vpcid                     string
	Subnetid                  string
	InternetGwid              string
	InternetGatewayAttachment string
	RouteTable                string
	SecurityGroupid           string
	Instanceid                string
	PublicDnsName             string
	AvailabilityZone          string

	// Cluster networking fields
	PublicSubnetid        string
	NatGatewayid          string
	PublicRouteTable      string
	CPSecurityGroupid     string
	WorkerSecurityGroupid string
	EIPAllocationid       string
	IAMInstanceProfileArn string

	// Region and AccountID are where the environment lives.
	Region    string
	AccountID string
}

type Provider struct {
	Tags        []types.Tag
	ec2         internalaws.EC2Client
	ssm         internalaws.SSMClient
	elbv2       internalaws.ELBv2Client
	sts         internalaws.STSClient
	amiResolver *ami.Resolver
	cacheFile   string
	sleep       func(time.Duration)
	// callerCIDR returns the caller's public IP as a /32; nil means
	// utils.GetIPAddress.
	callerCIDR func() (string, error)
	// writeCache writes env to the cache file at path; nil means
	// envcache.Write. Tests set it to fail a chosen write.
	writeCache func(env *v1alpha1.Environment, path string) error

	selectedAvailabilityZone     string
	letAWSChooseAvailabilityZone bool

	// region is the region ec2, ssm, elbv2 and sts act in.
	region string

	*v1alpha1.Environment
	log *logger.FunLogger
}

// Option is a functional option for configuring the Provider.
type Option func(*Provider)

// WithSleep sets a custom sleep function for the Provider.
// This is used in tests to eliminate real wall-clock delays.
func WithSleep(fn func(time.Duration)) Option {
	return func(p *Provider) {
		p.sleep = fn
	}
}

// WithEC2Client sets a custom EC2 client for the Provider.
// This is primarily used for testing to inject mock clients.
func WithEC2Client(client internalaws.EC2Client) Option {
	return func(p *Provider) {
		p.ec2 = client
	}
}

// WithSSMClient sets a custom SSM client for the Provider.
// This is primarily used for testing to inject mock clients.
func WithSSMClient(client internalaws.SSMClient) Option {
	return func(p *Provider) {
		p.ssm = client
	}
}

// WithELBv2Client sets a custom ELBv2 client for the Provider.
// This is primarily used for testing to inject mock clients.
func WithELBv2Client(client internalaws.ELBv2Client) Option {
	return func(p *Provider) {
		p.elbv2 = client
	}
}

// WithSTSClient sets a custom STS client for the Provider.
// This is primarily used for testing to inject mock clients.
func WithSTSClient(client internalaws.STSClient) Option {
	return func(p *Provider) {
		p.sts = client
	}
}

// WithCallerCIDR sets how the provider finds the caller's public IP, which
// goes into the security group's ingress rules; the default is
// utils.GetIPAddress. Tests pass a fixed address.
func WithCallerCIDR(fn func() (string, error)) Option {
	return func(p *Provider) {
		p.callerCIDR = fn
	}
}

// WithAMIResolver sets a custom AMI resolver for the Provider.
// This is primarily used for testing.
func WithAMIResolver(resolver *ami.Resolver) Option {
	return func(p *Provider) {
		p.amiResolver = resolver
	}
}

// Region returns the region a provider built for env acts in: the region
// env's status records, when env was read from a cache file that records
// one, else AWS_REGION when it is set, else spec.cluster.region for a
// cluster, else spec.region.
func Region(env v1alpha1.Environment) string {
	for _, prop := range env.Status.Properties {
		if prop.Name == RegionName && prop.Value != "" {
			return prop.Value
		}
	}
	if region := os.Getenv("AWS_REGION"); region != "" {
		return region
	}
	if env.Spec.Cluster != nil && env.Spec.Cluster.Region != "" {
		return env.Spec.Cluster.Region
	}
	return env.Spec.Region
}

// callerIP returns the caller's public IP as a /32.
func (p *Provider) callerIP() (string, error) {
	if p.callerCIDR != nil {
		return p.callerCIDR()
	}
	return utils.GetIPAddress()
}

// New creates a new AWS Provider with the given configuration.
// Optional functional options can be provided to customize the provider,
// such as injecting a mock EC2 client for testing.
func New(log *logger.FunLogger, env v1alpha1.Environment, cacheFile string,
	opts ...Option) (*Provider, error) {
	region := Region(env)
	standardTags := internalaws.StandardTags(env.Name)
	tags := make([]types.Tag, 0, len(standardTags))
	for _, t := range standardTags {
		tags = append(tags, types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
	}

	p := &Provider{
		Tags:        tags,
		cacheFile:   cacheFile,
		sleep:       time.Sleep,
		Environment: &env,
		log:         log,
		region:      region,
	}

	// Apply functional options
	for _, opt := range opts {
		opt(p)
	}

	// Create AWS clients if not injected (for testing)
	if p.ec2 == nil || p.ssm == nil || p.sts == nil {
		cfg, err := internalaws.LoadConfig(context.TODO(), log, region)
		if err != nil {
			return nil, err
		}
		// The region the SDK resolved, which is the profile's region when
		// region is empty.
		p.region = cfg.Region
		if p.ec2 == nil {
			p.ec2 = ec2.NewFromConfig(cfg)
		}
		if p.ssm == nil {
			p.ssm = ssm.NewFromConfig(cfg)
		}
		if p.elbv2 == nil {
			p.elbv2 = elasticloadbalancingv2.NewFromConfig(cfg)
		}
		if p.sts == nil {
			p.sts = sts.NewFromConfig(cfg)
		}
	}

	// Create AMI resolver if not injected
	if p.amiResolver == nil {
		p.amiResolver = ami.NewResolver(p.ec2, p.ssm, region)
	}

	return p, nil
}

// Name returns the name of the builder provisioner
func (p *Provider) Name() string { return Name }

// unmarsalCache unmarshals the cache file into the AWS struct
func (p *Provider) unmarsalCache() (*AWS, error) {
	_, cache, err := p.readCacheFile()
	return cache, err
}

// readCacheFile returns the environment the cache file records and the AWS
// resource IDs in its status properties.
func (p *Provider) readCacheFile() (*v1alpha1.Environment, *AWS, error) {
	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](p.cacheFile)
	if err != nil {
		return nil, nil, err
	}

	aws := &AWS{}

	for _, p := range env.Status.Properties {
		switch p.Name {
		case VpcID:
			aws.Vpcid = p.Value
		case SubnetID:
			aws.Subnetid = p.Value
		case InternetGwID:
			aws.InternetGwid = p.Value
		case InternetGatewayAttachment:
			aws.InternetGatewayAttachment = p.Value
		case RouteTable:
			aws.RouteTable = p.Value
		case SecurityGroupID:
			aws.SecurityGroupid = p.Value
		case InstanceID:
			aws.Instanceid = p.Value
		case PublicDnsName:
			aws.PublicDnsName = p.Value
		case AvailabilityZone:
			aws.AvailabilityZone = p.Value
		case PublicSubnetID:
			aws.PublicSubnetid = p.Value
		case NatGatewayID:
			aws.NatGatewayid = p.Value
		case PrivateRouteTable:
			aws.RouteTable = p.Value
		case PublicRouteTable:
			aws.PublicRouteTable = p.Value
		case CPSecurityGroupID:
			aws.CPSecurityGroupid = p.Value
		case WorkerSecurityGroupID:
			aws.WorkerSecurityGroupid = p.Value
		case EIPAllocationID:
			aws.EIPAllocationid = p.Value
		case IAMInstanceProfileArn:
			aws.IAMInstanceProfileArn = p.Value
		case RegionName:
			aws.Region = p.Value
		case AccountID:
			aws.AccountID = p.Value
		default:
			// Ignore non AWS infra properties
			continue
		}
	}

	return &env, aws, nil
}
