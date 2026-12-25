/*
 * Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

package cleanup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
	"github.com/NVIDIA/holodeck/internal/logger"
)

// Validation patterns for GitHub API parameters
var (
	repoPattern  = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+$`)
	runIDPattern = regexp.MustCompile(`^\d+$`)
)

// Default timeouts for cleanup operations
const (
	// DefaultOperationTimeout is the default timeout for individual AWS API operations
	DefaultOperationTimeout = 30 * time.Second
	// DefaultInstanceTerminationTimeout is the timeout for waiting for instances to terminate
	DefaultInstanceTerminationTimeout = 10 * time.Minute
	// DefaultVPCDeleteRetryDelay is the delay between VPC deletion retries
	DefaultVPCDeleteRetryDelay = 30 * time.Second
)

// defaultGitHubAPI is the base URL of the GitHub REST API.
const defaultGitHubAPI = "https://api.github.com"

// safeString safely dereferences a string pointer, returning "<nil>" if the pointer is nil
func safeString(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// Cleaner handles cleanup of AWS resources
type Cleaner struct {
	ec2   internalaws.EC2Client
	elbv2 internalaws.ELBv2Client
	eks   internalaws.EKSClient
	iam   internalaws.IAMClient
	elb   internalaws.ELBClient
	log   *logger.FunLogger

	// region is the region the clients act in.
	region string
	// sleep waits between polls and retries and returns the context's error
	// if it ends first.
	sleep func(ctx context.Context, d time.Duration) error
	// waiterDelay, when positive, is the fixed delay between the polls of
	// the EKS deleted-waiters; zero keeps the SDK defaults.
	waiterDelay time.Duration
	// now is the clock that bounds the ENI drain and ages the roles the
	// orphan-role sweep finds.
	now func() time.Time

	// sts reads the account of the caller's credentials; nil means a client
	// from the default AWS config of the cleaner's region.
	sts internalaws.STSClient
	// account, when set, is the account the caller's credentials must
	// belong to.
	account string
	// githubToken authenticates the GitHub API calls.
	githubToken string
	// githubAPI is the base URL of the GitHub REST API, and githubTransport
	// the transport its requests use (nil: http.DefaultTransport).
	githubAPI       string
	githubTransport http.RoundTripper

	// scope, when set, is what a VPC cleanup verified before its first
	// write; its clients then refuse writes to anything else (scoped).
	scope *vpcScope
}

// CleanerOption is a functional option for configuring the Cleaner.
type CleanerOption func(*Cleaner)

// WithEC2Client sets a custom EC2 client for the Cleaner.
// This is primarily used for testing to inject mock clients.
func WithEC2Client(client internalaws.EC2Client) CleanerOption {
	return func(c *Cleaner) {
		c.ec2 = client
	}
}

// WithELBv2Client sets a custom ELBv2 client for the Cleaner.
// This is primarily used for testing to inject mock clients.
func WithELBv2Client(client internalaws.ELBv2Client) CleanerOption {
	return func(c *Cleaner) {
		c.elbv2 = client
	}
}

// WithEKSClient sets a custom EKS client for the Cleaner.
// This is primarily used for testing to inject fake clients.
func WithEKSClient(client internalaws.EKSClient) CleanerOption {
	return func(c *Cleaner) {
		c.eks = client
	}
}

// WithIAMClient sets a custom IAM client for the Cleaner.
// This is primarily used for testing to inject fake clients.
func WithIAMClient(client internalaws.IAMClient) CleanerOption {
	return func(c *Cleaner) {
		c.iam = client
	}
}

// WithELBClient sets a custom Classic Load Balancer client for the Cleaner.
// This is primarily used for testing to inject fake clients.
func WithELBClient(client internalaws.ELBClient) CleanerOption {
	return func(c *Cleaner) {
		c.elb = client
	}
}

// WithSleep replaces the wait between polls and retries. The default is a
// timer that returns the context's error if the context ends first. Tests
// use it to eliminate real wall-clock delays.
func WithSleep(fn func(ctx context.Context, d time.Duration) error) CleanerOption {
	return func(c *Cleaner) {
		c.sleep = fn
	}
}

// WithEKSWaiterDelay sets both the minimum and the maximum delay between the
// polls of the EKS node group and cluster deleted-waiters.
func WithEKSWaiterDelay(d time.Duration) CleanerOption {
	return func(c *Cleaner) {
		c.waiterDelay = d
	}
}

// WithClock replaces the clock that bounds the ENI drain and ages the roles
// SweepOrphanEKSRoles finds; the default is time.Now.
func WithClock(now func() time.Time) CleanerOption {
	return func(c *Cleaner) {
		c.now = now
	}
}

// WithSTSClient sets the STS client the Cleaner reads the caller's account
// with.
func WithSTSClient(client internalaws.STSClient) CleanerOption {
	return func(c *Cleaner) {
		c.sts = client
	}
}

// WithAccount sets the AWS account the caller's credentials must belong to.
func WithAccount(account string) CleanerOption {
	return func(c *Cleaner) {
		c.account = account
	}
}

// WithGitHubToken sets the token for the GitHub API calls.
func WithGitHubToken(token string) CleanerOption {
	return func(c *Cleaner) {
		c.githubToken = token
	}
}

// WithGitHubAPI sets the base URL of the GitHub REST API, such as
// GITHUB_API_URL, and the transport of its requests. An empty baseURL or a
// nil transport leaves that part as it is: by default
// https://api.github.com and http.DefaultTransport. The base URL must be
// https://<host>[/<path>]; with any other, CleanupVPC sends nothing and
// refuses.
func WithGitHubAPI(baseURL string, transport http.RoundTripper) CleanerOption {
	return func(c *Cleaner) {
		if baseURL != "" {
			c.githubAPI = baseURL
		}
		if transport != nil {
			c.githubTransport = transport
		}
	}
}

// sleepContext waits for d, or returns the context's error if it ends first.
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

// New creates a new AWS resource cleaner.
// Optional functional options can be provided to customize the cleaner,
// such as injecting a mock EC2 client for testing.
func New(log *logger.FunLogger, region string,
	opts ...CleanerOption) (*Cleaner, error) {
	c := &Cleaner{
		log:       log,
		region:    region,
		sleep:     sleepContext,
		now:       time.Now,
		githubAPI: defaultGitHubAPI,
	}

	// Apply functional options
	for _, opt := range opts {
		opt(c)
	}

	// If any client was not injected, create the missing ones from shared
	// config
	if c.ec2 == nil || c.elbv2 == nil || c.eks == nil || c.iam == nil || c.elb == nil {
		// Use Background here because New is a top-level initializer
		// without caller-provided context.
		cfg, err := internalaws.LoadConfig(context.Background(), log, region)
		if err != nil {
			return nil, fmt.Errorf("failed to load AWS config: %w", err)
		}
		if c.ec2 == nil {
			c.ec2 = ec2.NewFromConfig(cfg)
		}
		if c.elbv2 == nil {
			c.elbv2 = elasticloadbalancingv2.NewFromConfig(cfg)
		}
		if c.eks == nil {
			c.eks = eks.NewFromConfig(cfg)
		}
		if c.iam == nil {
			c.iam = iam.NewFromConfig(cfg)
		}
		if c.elb == nil {
			c.elb = elasticloadbalancing.NewFromConfig(cfg)
		}
	}

	return c, nil
}

// GetTagValue retrieves a tag value for a given VPC.
// The provided context controls cancellation and timeout for the AWS API call.
func (c *Cleaner) GetTagValue(ctx context.Context, vpcID, key string) (string, error) {
	input := &ec2.DescribeTagsInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("resource-id"),
				Values: []string{vpcID},
			},
			{
				Name:   aws.String("key"),
				Values: []string{key},
			},
		},
	}

	result, err := c.ec2.DescribeTags(ctx, input)
	if err != nil {
		return "", fmt.Errorf("failed to describe tags: %w", err)
	}

	if len(result.Tags) == 0 {
		return "", nil
	}

	return *result.Tags[0].Value, nil
}

// CleanupVPC deletes vpcID and everything in it, as DeleteVPCResources
// does, once the GitHub Actions run that made it is proven finished: the
// run its tags name (GitHubRepository, GitHubRunId, GitHubRunAttempt,
// GitHubRunNumber, GitHubWorkflow) is completed and every job of the tagged
// and of the latest attempt is completed (proveRunFinished). Without that
// proof, whatever the reason (no token, an API URL that is not https, an
// HTTP error, a redirect, a malformed or incomplete answer, a running job),
// it deletes nothing and returns a *RunProofError. The token is the one
// WithGitHubToken gave, sent only to the API WithGitHubAPI named. A VPC
// that is already gone needs no proof, as in DeleteVPCResources.
func (c *Cleaner) CleanupVPC(ctx context.Context, vpcID string) error {
	return c.cleanVPC(ctx, vpcID, true)
}

// DeleteVPCResources deletes all resources associated with a VPC, without
// asking GitHub whether the run that made it finished: the forced cleanup.
// The provided context controls cancellation and timeout for all operations.
// If the context is cancelled, cleanup will stop and return an error.
//
// A VPC that DescribeVpcs no longer finds in the cleaner's account and
// region has nothing left to delete: it returns nil without a write, so a
// cleanup that runs again after a full one succeeds.
//
// Before its first write it verifies the VPC and everything it would write
// to, and deletes nothing unless all of it passes (*VPCOwnershipError):
// the cleaner has a region; the credentials are of the account WithAccount
// pinned, when it did; the VPC is of that account, tagged Project=holodeck
// with a Name; and each subnet, route table, internet gateway, security
// group, instance, network interface, load balancer, target group, EKS
// cluster, node group and node role is of that account and region and
// carries the VPC's Project and GitHub run tags, or, for what Kubernetes
// and EKS make, is tagged for one of the VPC's clusters. AWS's main route
// table and default security group need only the account. Each write
// then goes only to what passed; a write to anything else, or one AWS
// denies, stops the cleanup there, and a later run resumes from what is
// left. Only a denied revoke of security group rules is a warning: the
// delete of the group then shows whether it was needed.
//
// It first tears down the EKS clusters in the VPC (teardownEKSClusters).
// An error there is returned and nothing else is deleted: deleting subnets
// under a live cluster only fails later and leaves the cluster billing. When
// the VPC held a cluster, that teardown also deleted the VPC and the steps
// below do not run. A caller whose eks:ListClusters is denied gets a
// warning and the steps below, as before EKS support. Those steps delete
// the VPC's available network interfaces after its instances, so a VPC
// whose cluster is already gone does not keep the ones the VPC CNI leaked.
func (c *Cleaner) DeleteVPCResources(ctx context.Context, vpcID string) error {
	return c.cleanVPC(ctx, vpcID, false)
}

// cleanVPC verifies vpcID and what is in it (checkVPC, inventory), and the
// run that made it when proof is set, then deletes it with clients that
// refuse writes to anything it did not verify.
func (c *Cleaner) cleanVPC(ctx context.Context, vpcID string, proof bool) error {
	s, tags, err := c.checkVPC(ctx, vpcID)
	if err != nil {
		return err
	}
	if s == nil {
		return nil
	}
	if proof {
		if err := c.proveRunFinished(ctx, tags); err != nil {
			return &RunProofError{VpcID: vpcID, Reason: err.Error()}
		}
	}
	if err := c.inventory(ctx, s); err != nil {
		return err
	}
	return c.scoped(s).deleteVPCResources(ctx, vpcID)
}

// vpcClusters returns the EKS clusters in vpcID that the cleanup tears
// down: those its scope verified, or, without a scope, those
// findEKSClustersInVPC finds.
func (c *Cleaner) vpcClusters(ctx context.Context, vpcID string) ([]eksCluster, error) {
	if c.scope != nil {
		return c.scope.clusters, nil
	}
	return c.findEKSClustersInVPC(ctx, vpcID)
}

// deleteVPCResources runs the steps DeleteVPCResources documents.
func (c *Cleaner) deleteVPCResources(ctx context.Context, vpcID string) error {
	c.log.Info("Starting cleanup of resources in VPC: %s", vpcID)

	// Check for context cancellation before each step
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled: %w", err)
	}

	clusters, err := c.vpcClusters(ctx, vpcID)
	if err != nil {
		return fmt.Errorf("find and tear down eks clusters in %s: %w", vpcID, err)
	}
	hadCluster, err := c.teardownEKSClusters(ctx, vpcID, clusters)
	if err != nil {
		return fmt.Errorf("find and tear down eks clusters in %s: %w", vpcID, err)
	}
	if hadCluster {
		c.log.Info("Successfully deleted the EKS clusters in VPC %s and the VPC", vpcID)
		return nil
	}

	// Delete load balancers (NLBs/ALBs) — must happen before subnets/IGW/VPC
	if err := c.deleteLoadBalancers(ctx, vpcID); err != nil {
		if stopsCleanup(err) {
			return fmt.Errorf("failed to delete load balancers: %w", err)
		}
		c.log.Warning("Failed to delete load balancers: %v", err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled after load balancer deletion: %w", err)
	}

	// Delete instances
	if err := c.deleteInstances(ctx, vpcID); err != nil {
		return fmt.Errorf("failed to delete instances: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled after instance deletion: %w", err)
	}

	// Delete the network interfaces left in state available, which block the
	// subnets and the VPC: the VPC CNI leaks some, and an EKS teardown that
	// stopped after its cluster was gone but before its own drain leaves them
	// in a VPC that no longer holds a cluster.
	if _, err := c.deleteAvailableNetworkInterfaces(ctx, vpcID); err != nil {
		if stopsCleanup(err) {
			return fmt.Errorf("failed to delete network interfaces: %w", err)
		}
		c.log.Warning("Failed to delete available network interfaces: %v", err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled after network interface deletion: %w", err)
	}

	// Delete security groups
	if err := c.deleteSecurityGroups(ctx, vpcID); err != nil {
		return fmt.Errorf("failed to delete security groups: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled after security group deletion: %w", err)
	}

	// Delete subnets
	if err := c.deleteSubnets(ctx, vpcID); err != nil {
		return fmt.Errorf("failed to delete subnets: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled after subnet deletion: %w", err)
	}

	// Delete route tables
	if err := c.deleteRouteTables(ctx, vpcID); err != nil {
		return fmt.Errorf("failed to delete route tables: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled after route table deletion: %w", err)
	}

	// Delete internet gateways
	if err := c.deleteInternetGateways(ctx, vpcID); err != nil {
		return fmt.Errorf("failed to delete internet gateways: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cleanup cancelled after internet gateway deletion: %w", err)
	}

	// Delete VPC with retry
	if err := c.deleteVPC(ctx, vpcID); err != nil {
		return fmt.Errorf("failed to delete VPC: %w", err)
	}

	c.log.Info("Successfully deleted VPC %s and all associated resources", vpcID)
	return nil
}

func (c *Cleaner) deleteInstances(ctx context.Context, vpcID string) error {
	// Describe instances in the VPC
	input := &ec2.DescribeInstancesInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("vpc-id"),
				Values: []string{vpcID},
			},
			{
				Name:   aws.String("instance-state-name"),
				Values: []string{"running", "stopped", "stopping", "pending", "shutting-down"},
			},
		},
	}

	result, err := c.ec2.DescribeInstances(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to describe instances: %w", err)
	}

	var instanceIDs []string
	for _, reservation := range result.Reservations {
		for _, instance := range reservation.Instances {
			instanceIDs = append(instanceIDs, *instance.InstanceId)
		}
	}

	if len(instanceIDs) == 0 {
		c.log.Info("No instances found to delete")
		return nil
	}

	// Terminate instances
	terminateInput := &ec2.TerminateInstancesInput{
		InstanceIds:    instanceIDs,
		SkipOsShutdown: new(true),
	}

	_, err = c.ec2.TerminateInstances(ctx, terminateInput)
	if err != nil {
		return fmt.Errorf("failed to terminate instances: %w", err)
	}

	c.log.Info("Terminated %d instances, waiting for termination", len(instanceIDs))

	// Wait for instances to terminate with timeout
	waiter := ec2.NewInstanceTerminatedWaiter(c.ec2)
	err = waiter.Wait(ctx, &ec2.DescribeInstancesInput{
		InstanceIds: instanceIDs,
	}, DefaultInstanceTerminationTimeout)
	if err != nil {
		return fmt.Errorf("failed waiting for instances to terminate: %w", err)
	}

	return nil
}

func (c *Cleaner) deleteSecurityGroups(ctx context.Context, vpcID string) error {
	// Describe security groups
	input := &ec2.DescribeSecurityGroupsInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("vpc-id"),
				Values: []string{vpcID},
			},
		},
	}

	result, err := c.ec2.DescribeSecurityGroups(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to describe security groups: %w", err)
	}

	// Get default security group ID for later use
	var defaultSGID string
	var nonDefaultSGs []types.SecurityGroup
	for _, sg := range result.SecurityGroups {
		if sg.GroupName != nil && *sg.GroupName == "default" {
			if sg.GroupId != nil {
				defaultSGID = *sg.GroupId
			}
		} else {
			nonDefaultSGs = append(nonDefaultSGs, sg)
		}
	}

	// First, detach security groups from ENIs
	for _, sg := range nonDefaultSGs {
		// Check for context cancellation
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("context cancelled during security group cleanup: %w", err)
		}

		// Find ENIs using this security group
		eniInput := &ec2.DescribeNetworkInterfacesInput{
			Filters: []types.Filter{
				{
					Name:   aws.String("group-id"),
					Values: []string{*sg.GroupId},
				},
			},
		}

		eniResult, err := c.ec2.DescribeNetworkInterfaces(ctx, eniInput)
		if err != nil {
			c.log.Warning("Failed to describe ENIs for security group %s: %v", safeString(sg.GroupId), err)
			continue
		}

		// Modify ENIs to use default security group
		for _, eni := range eniResult.NetworkInterfaces {
			if defaultSGID != "" {
				modifyInput := &ec2.ModifyNetworkInterfaceAttributeInput{
					NetworkInterfaceId: eni.NetworkInterfaceId,
					Groups:             []string{defaultSGID},
				}

				_, err = c.ec2.ModifyNetworkInterfaceAttribute(ctx, modifyInput)
				if stopsCleanup(err) {
					return fmt.Errorf("move network interface %s to the default security group: %w",
						safeString(eni.NetworkInterfaceId), err)
				}
				if err != nil {
					c.log.Warning("Failed to modify ENI %s: %v", safeString(eni.NetworkInterfaceId), err)
				}
			}
		}
	}

	// Revoke the ingress/egress rules that name another SG. Without this, SGs
	// that reference each other (e.g., CP allows traffic from Worker and vice
	// versa) cannot be deleted due to DependencyViolation. All other rules
	// block no delete and are left alone. A failed revoke, also a denied one,
	// is only logged: the deletes below then decide.
	for _, sg := range nonDefaultSGs {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("context cancelled during SG rule revocation: %w", err)
		}

		if perms := rulesNamingOtherGroups(sg.IpPermissions, sg.GroupId); len(perms) > 0 {
			_, err := c.ec2.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{
				GroupId:       sg.GroupId,
				IpPermissions: perms,
			})
			if isUnverified(err) {
				return fmt.Errorf("revoke ingress rules of security group %s: %w", safeString(sg.GroupId), err)
			}
			if err != nil {
				c.log.Warning("Failed to revoke ingress rules for %s (ec2:RevokeSecurityGroupIngress): %v", safeString(sg.GroupId), err)
			}
		}

		if perms := rulesNamingOtherGroups(sg.IpPermissionsEgress, sg.GroupId); len(perms) > 0 {
			_, err := c.ec2.RevokeSecurityGroupEgress(ctx, &ec2.RevokeSecurityGroupEgressInput{
				GroupId:       sg.GroupId,
				IpPermissions: perms,
			})
			if isUnverified(err) {
				return fmt.Errorf("revoke egress rules of security group %s: %w", safeString(sg.GroupId), err)
			}
			if err != nil {
				c.log.Warning("Failed to revoke egress rules for %s (ec2:RevokeSecurityGroupEgress): %v", safeString(sg.GroupId), err)
			}
		}
	}

	if err := c.deleteEachSecurityGroup(ctx, nonDefaultSGs); err != nil {
		return err
	}

	c.log.Info("Deleted %d security groups", len(nonDefaultSGs))
	return nil
}

// deleteEachSecurityGroup deletes groups. A group that a rule of another
// group still names fails with DependencyViolation until that other group is
// gone, so the groups that failed this way are tried again after each pass
// that deleted a group. The result does not depend on the order of groups. A
// group that stays is logged once, with its last error.
func (c *Cleaner) deleteEachSecurityGroup(ctx context.Context, groups []types.SecurityGroup) error {
	blocked := map[string]error{}
	defer func() {
		for _, sg := range groups {
			if err := blocked[safeString(sg.GroupId)]; err != nil {
				c.log.Warning("Failed to delete security group %s: %v", safeString(sg.GroupId), err)
			}
		}
	}()

	remaining := groups
	for deleted := true; deleted; {
		deleted = false
		var again []types.SecurityGroup
		for _, sg := range remaining {
			id := safeString(sg.GroupId)
			_, err := c.ec2.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: sg.GroupId})
			delete(blocked, id)
			switch {
			case err == nil:
				deleted = true
			case stopsCleanup(err):
				return fmt.Errorf("delete security group %s: %w", id, err)
			case strings.Contains(err.Error(), "DependencyViolation"):
				blocked[id] = err
				again = append(again, sg)
			case !strings.Contains(err.Error(), "InvalidGroup.NotFound"):
				c.log.Warning("Failed to delete security group %s: %v", id, err)
			}
		}
		remaining = again
	}
	return nil
}

// rulesNamingOtherGroups returns the part of perms, rules of security group
// self, that names another security group. Address ranges, prefix lists and
// pairs that name self are left out: they do not keep a group from being
// deleted. perms is not modified.
func rulesNamingOtherGroups(perms []types.IpPermission, self *string) []types.IpPermission {
	var out []types.IpPermission
	for _, p := range perms {
		var pairs []types.UserIdGroupPair
		for _, pair := range p.UserIdGroupPairs {
			if aws.ToString(pair.GroupId) != aws.ToString(self) {
				pairs = append(pairs, pair)
			}
		}
		if len(pairs) == 0 {
			continue
		}
		p.UserIdGroupPairs = pairs
		p.IpRanges, p.Ipv6Ranges, p.PrefixListIds = nil, nil, nil
		out = append(out, p)
	}
	return out
}

func (c *Cleaner) deleteSubnets(ctx context.Context, vpcID string) error {
	// Describe subnets
	input := &ec2.DescribeSubnetsInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("vpc-id"),
				Values: []string{vpcID},
			},
		},
	}

	result, err := c.ec2.DescribeSubnets(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to describe subnets: %w", err)
	}

	// Delete each subnet
	for _, subnet := range result.Subnets {
		deleteInput := &ec2.DeleteSubnetInput{
			SubnetId: subnet.SubnetId,
		}

		_, err = c.ec2.DeleteSubnet(ctx, deleteInput)
		if stopsCleanup(err) {
			return fmt.Errorf("delete subnet %s: %w", safeString(subnet.SubnetId), err)
		}
		if err != nil {
			if !strings.Contains(err.Error(), "InvalidSubnetID.NotFound") {
				c.log.Warning("Failed to delete subnet %s: %v", safeString(subnet.SubnetId), err)
			}
		}
	}

	c.log.Info("Deleted %d subnets", len(result.Subnets))
	return nil
}

func (c *Cleaner) deleteRouteTables(ctx context.Context, vpcID string) error {
	// Describe route tables
	input := &ec2.DescribeRouteTablesInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("vpc-id"),
				Values: []string{vpcID},
			},
		},
	}

	result, err := c.ec2.DescribeRouteTables(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to describe route tables: %w", err)
	}

	// Find main route table and non-main route tables
	var mainRouteTableID string
	var nonMainRouteTables []types.RouteTable

	for _, rt := range result.RouteTables {
		isMain := false
		for _, assoc := range rt.Associations {
			if assoc.Main != nil && *assoc.Main {
				isMain = true
				if rt.RouteTableId != nil {
					mainRouteTableID = *rt.RouteTableId
				}
				break
			}
		}
		if !isMain {
			nonMainRouteTables = append(nonMainRouteTables, rt)
		}
	}

	// Replace associations for non-main route tables
	if mainRouteTableID != "" {
		for _, rt := range nonMainRouteTables {
			for _, assoc := range rt.Associations {
				if assoc.RouteTableAssociationId != nil {
					replaceInput := &ec2.ReplaceRouteTableAssociationInput{
						AssociationId: assoc.RouteTableAssociationId,
						RouteTableId:  &mainRouteTableID,
					}

					_, err = c.ec2.ReplaceRouteTableAssociation(ctx, replaceInput)
					if stopsCleanup(err) {
						return fmt.Errorf("replace route table association %s: %w", safeString(assoc.RouteTableAssociationId), err)
					}
					if err != nil {
						c.log.Warning("Failed to replace route table association: %v", err)
					}
				}
			}
		}
	}

	// Delete non-main route tables
	for _, rt := range nonMainRouteTables {
		deleteInput := &ec2.DeleteRouteTableInput{
			RouteTableId: rt.RouteTableId,
		}

		_, err = c.ec2.DeleteRouteTable(ctx, deleteInput)
		if stopsCleanup(err) {
			return fmt.Errorf("delete route table %s: %w", safeString(rt.RouteTableId), err)
		}
		if err != nil {
			if !strings.Contains(err.Error(), "InvalidRouteTableID.NotFound") {
				c.log.Warning("Failed to delete route table %s: %v", safeString(rt.RouteTableId), err)
			}
		}
	}

	c.log.Info("Deleted %d route tables", len(nonMainRouteTables))
	return nil
}

func (c *Cleaner) deleteInternetGateways(ctx context.Context, vpcID string) error {
	// Describe internet gateways
	input := &ec2.DescribeInternetGatewaysInput{
		Filters: []types.Filter{
			{
				Name:   aws.String("attachment.vpc-id"),
				Values: []string{vpcID},
			},
		},
	}

	result, err := c.ec2.DescribeInternetGateways(ctx, input)
	if err != nil {
		return fmt.Errorf("failed to describe internet gateways: %w", err)
	}

	// Detach and delete each internet gateway
	for _, igw := range result.InternetGateways {
		// Detach from VPC
		detachInput := &ec2.DetachInternetGatewayInput{
			InternetGatewayId: igw.InternetGatewayId,
			VpcId:             &vpcID,
		}

		_, err = c.ec2.DetachInternetGateway(ctx, detachInput)
		if stopsCleanup(err) {
			return fmt.Errorf("detach internet gateway %s: %w", safeString(igw.InternetGatewayId), err)
		}
		if err != nil {
			errMsg := err.Error()
			if !strings.Contains(errMsg, "Gateway.NotAttached") &&
				!strings.Contains(errMsg, "InvalidInternetGatewayID.NotFound") {
				c.log.Warning("Failed to detach internet gateway %s: %v", safeString(igw.InternetGatewayId), err)
			}
		}

		// Delete internet gateway
		deleteInput := &ec2.DeleteInternetGatewayInput{
			InternetGatewayId: igw.InternetGatewayId,
		}

		_, err = c.ec2.DeleteInternetGateway(ctx, deleteInput)
		if stopsCleanup(err) {
			return fmt.Errorf("delete internet gateway %s: %w", safeString(igw.InternetGatewayId), err)
		}
		if err != nil {
			if !strings.Contains(err.Error(), "InvalidInternetGatewayID.NotFound") {
				c.log.Warning("Failed to delete internet gateway %s: %v", safeString(igw.InternetGatewayId), err)
			}
		}
	}

	c.log.Info("Deleted %d internet gateways", len(result.InternetGateways))
	return nil
}

func (c *Cleaner) deleteVPC(ctx context.Context, vpcID string) error {
	// Try to delete VPC with retries
	attempts := 0
	maxAttempts := 3

	for attempts < maxAttempts {
		// Check for context cancellation
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("VPC deletion cancelled: %w", err)
		}

		deleteInput := &ec2.DeleteVpcInput{
			VpcId: &vpcID,
		}

		_, err := c.ec2.DeleteVpc(ctx, deleteInput)
		if err == nil {
			c.log.Info("Successfully deleted VPC: %s", vpcID)
			return nil
		}

		// VPC already deleted — treat as success
		if strings.Contains(err.Error(), "InvalidVpcID.NotFound") {
			c.log.Info("VPC %s already deleted", vpcID)
			return nil
		}
		if stopsCleanup(err) {
			return fmt.Errorf("delete vpc %s: %w", vpcID, err)
		}

		attempts++
		if attempts < maxAttempts {
			c.log.Warning("Failed to delete VPC %s (attempt %d/%d): %v. Retrying in %v...",
				vpcID, attempts, maxAttempts, err, DefaultVPCDeleteRetryDelay)

			// Wait, respecting context cancellation, then try again
			if err := c.sleep(ctx, DefaultVPCDeleteRetryDelay); err != nil {
				return fmt.Errorf("VPC deletion cancelled during retry wait: %w", err)
			}
		}
	}

	return fmt.Errorf("failed to delete VPC %s after %d attempts", vpcID, maxAttempts)
}

// Target groups that ELBv2 still reports in use right after their load
// balancer's delete are deleted again every targetGroupDeleteRetryDelay, up
// to targetGroupDeleteAttempts deletes in all.
const (
	targetGroupDeleteAttempts   = 12
	targetGroupDeleteRetryDelay = 10 * time.Second
)

// deleteLoadBalancers deletes every ELBv2 load balancer in vpcID, its
// listeners and the target groups they forward to. It lists a load
// balancer's target groups first, since a target group names its load
// balancer only while a listener forwards to it. A failed list keeps that
// load balancer and its listeners, so a rerun can list the groups again.
// The target groups go after the load balancer, whose delete also deletes
// the listeners, so a failed listener delete cannot keep a group in use;
// they go even when the load balancer delete fails, since a deleted
// listener may have freed them. A failed load balancer delete is logged.
// Once its load balancer is gone nothing finds a target group again, so a
// failed list or target group delete is returned, joined with the others,
// after every load balancer was tried. A write AWS denies or the scope
// refuses (stopsCleanup) ends the step at its load balancer instead; once
// its listeners are deleted, the step first tries all of its target
// groups, which no later list would find.
func (c *Cleaner) deleteLoadBalancers(ctx context.Context, vpcID string) error {
	// Describe all load balancers and filter by VPC
	describeInput := &elasticloadbalancingv2.DescribeLoadBalancersInput{}
	result, err := c.elbv2.DescribeLoadBalancers(ctx, describeInput)
	if err != nil {
		return fmt.Errorf("failed to describe load balancers: %w", err)
	}

	var count int
	var errs []error
	for _, lb := range result.LoadBalancers {
		if lb.VpcId == nil || *lb.VpcId != vpcID {
			continue
		}

		lbArn := aws.ToString(lb.LoadBalancerArn)
		lbName := aws.ToString(lb.LoadBalancerName)

		tgArns, err := c.lbTargetGroups(ctx, lbArn)
		if err != nil {
			if stopsCleanup(err) {
				return errors.Join(append(errs, err)...)
			}
			c.log.Warning("Keeping load balancer %s: %v", lbName, err)
			errs = append(errs, err)
			continue
		}
		c.log.Info("Deleting load balancer %s (%s)", lbName, lbArn)

		// Delete listeners
		if err := c.deleteLBListeners(ctx, lbArn); err != nil {
			if stopsCleanup(err) {
				return errors.Join(append(errs, err)...)
			}
			c.log.Warning("Failed to delete listeners for %s: %v", lbName, err)
		}

		// Delete the load balancer
		_, err = c.elbv2.DeleteLoadBalancer(ctx, &elasticloadbalancingv2.DeleteLoadBalancerInput{
			LoadBalancerArn: aws.String(lbArn),
		})
		if stopsCleanup(err) {
			// Its listener deletes may have freed the target groups, which
			// no later list finds: delete them before stopping.
			errs = append(errs, fmt.Errorf("delete load balancer %s: %w", lbArn, err))
			return errors.Join(append(errs, c.deleteTargetGroups(ctx, tgArns))...)
		}
		if err != nil {
			c.log.Warning("Failed to delete load balancer %s: %v", lbName, err)
		} else {
			count++
		}

		if err := c.deleteTargetGroups(ctx, tgArns); err != nil {
			if stopsCleanup(err) {
				return errors.Join(append(errs, err)...)
			}
			errs = append(errs, err)
		}
	}

	if count > 0 {
		c.log.Info("Deleted %d load balancer(s), waiting for ENIs to detach", count)
		// NLBs take time to fully decommission and release ENIs.
		// Wait briefly to allow ENI cleanup before subnet deletion.
		if err := c.sleep(ctx, 30*time.Second); err != nil {
			return errors.Join(append(errs, fmt.Errorf("cancelled waiting for LB decommission: %w", err))...)
		}
	}

	return errors.Join(errs...)
}

func (c *Cleaner) deleteLBListeners(ctx context.Context, lbArn string) error {
	result, err := c.elbv2.DescribeListeners(ctx, &elasticloadbalancingv2.DescribeListenersInput{
		LoadBalancerArn: aws.String(lbArn),
	})
	if err != nil {
		return fmt.Errorf("failed to describe listeners: %w", err)
	}

	for _, listener := range result.Listeners {
		_, err := c.elbv2.DeleteListener(ctx, &elasticloadbalancingv2.DeleteListenerInput{
			ListenerArn: listener.ListenerArn,
		})
		if stopsCleanup(err) {
			return fmt.Errorf("delete listener %s: %w", safeString(listener.ListenerArn), err)
		}
		if err != nil {
			c.log.Warning("Failed to delete listener %s: %v", safeString(listener.ListenerArn), err)
		}
	}
	return nil
}

// lbTargetGroups returns the ARNs of the target groups the load balancer
// lbArn uses.
func (c *Cleaner) lbTargetGroups(ctx context.Context, lbArn string) ([]string, error) {
	result, err := c.elbv2.DescribeTargetGroups(ctx, &elasticloadbalancingv2.DescribeTargetGroupsInput{
		LoadBalancerArn: aws.String(lbArn),
	})
	if err != nil {
		return nil, fmt.Errorf("describe target groups of load balancer %s: %w", lbArn, err)
	}

	var arns []string
	for _, tg := range result.TargetGroups {
		if arn := aws.ToString(tg.TargetGroupArn); arn != "" {
			arns = append(arns, arn)
		}
	}
	return arns, nil
}

// deleteTargetGroups deletes the target groups tgArns. It tries each one,
// even past a failure that stops the cleanup (stopsCleanup): no later run
// finds a group of a deleted load balancer, so one it did not try would be
// left unnamed. It returns the failures joined; the caller stops on them.
func (c *Cleaner) deleteTargetGroups(ctx context.Context, tgArns []string) error {
	var errs []error
	for _, arn := range tgArns {
		if err := c.deleteTargetGroup(ctx, arn); err != nil {
			c.log.Warning("Failed to delete target group %s: %v", arn, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// deleteTargetGroup deletes the target group arn, treating NotFound as done.
// A ResourceInUse answer is retried: ELBv2 can report a group in use for a
// short while after the listeners that forwarded to it are gone.
func (c *Cleaner) deleteTargetGroup(ctx context.Context, arn string) error {
	for attempt := 1; ; attempt++ {
		_, err := c.elbv2.DeleteTargetGroup(ctx, &elasticloadbalancingv2.DeleteTargetGroupInput{
			TargetGroupArn: aws.String(arn),
		})
		switch {
		case err == nil:
			return nil
		case strings.Contains(err.Error(), "TargetGroupNotFound"):
			return nil
		case !strings.Contains(err.Error(), "ResourceInUse"):
			return fmt.Errorf("delete target group %s: %w", arn, err)
		case attempt == targetGroupDeleteAttempts:
			return fmt.Errorf("delete target group %s after %d attempts: %w", arn, attempt, err)
		}
		if err := c.sleep(ctx, targetGroupDeleteRetryDelay); err != nil {
			return fmt.Errorf("delete target group %s: wait to retry: %w", arn, err)
		}
	}
}
