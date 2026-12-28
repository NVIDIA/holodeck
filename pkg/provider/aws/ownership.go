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

package aws

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
)

// The bounds of the recheck of instances EC2 does not find
// (ownershipCheck.instance). EC2's guide on eventual consistency asks for
// waits that start at a couple of seconds and grow to a few minutes.
const (
	instanceRecheckDelay   = 2 * time.Second
	instanceRecheckTimeout = 2 * time.Minute
)

// OwnershipError reports a resource that the cache file records, that still
// exists, and that does not belong to the environment the cache file records.
// Delete returns it before it makes any request that changes a resource.
type OwnershipError struct {
	// Environment is the environment name the cache file records.
	Environment string
	// Resource is the kind of resource, such as "instance" or "subnet".
	Resource string
	// ID is the resource ID the cache file records.
	ID string
	// Reason names the check the resource failed.
	Reason string
}

func (e *OwnershipError) Error() string {
	return fmt.Sprintf("%s %s does not belong to environment %q: %s; no resources were deleted",
		e.Resource, e.ID, e.Environment, e.Reason)
}

// ResourceID returns the ID of the resource that failed the check.
func (e *OwnershipError) ResourceID() string {
	return e.ID
}

// ownedResources is what Delete acts on once every recorded resource passed
// the ownership check.
type ownedResources struct {
	// cache holds the recorded IDs; the IDs of resources already gone are
	// cleared, so Delete does not request them again.
	cache AWS
	// instanceIDs are the recorded instances that are not terminated.
	instanceIDs []string
	// nlb is the recorded load balancer and its target group, or nil when
	// none is recorded or it is gone.
	nlb *ClusterCache
}

// recordedInstanceIDs returns the instance IDs the cache file records: the
// cluster nodes in status.cluster and the instance-id property.
func recordedInstanceIDs(cache *AWS, cluster *v1alpha1.ClusterStatus) []string {
	var ids []string
	if cluster != nil {
		for _, node := range cluster.Nodes {
			if node.InstanceID != "" && !slices.Contains(ids, node.InstanceID) {
				ids = append(ids, node.InstanceID)
			}
		}
	}
	if cache.Instanceid != "" && !slices.Contains(ids, cache.Instanceid) {
		ids = append(ids, cache.Instanceid)
	}
	return ids
}

// verifyRecordedResources describes every resource the cache file records
// and checks it belongs to the environment named envName: its Name tag is the
// one Create gives it and it is in the recorded VPC. tgArn is the recorded
// target group of an HA cluster, "" when none is recorded. It makes no
// request that changes a resource. A resource that is gone counts as
// deleted. A resource that exists and fails the check makes it return an
// *OwnershipError; an error describing a resource is returned as is.
func (p *Provider) verifyRecordedResources(envName string, cache *AWS, cluster *v1alpha1.ClusterStatus, tgArn string) (*ownedResources, error) {
	owned := &ownedResources{cache: *cache}
	c := &ownershipCheck{p: p, env: envName, vpcID: cache.Vpcid}
	o := &owned.cache

	// The VPC comes first: every other resource is checked against it.
	checks := []struct {
		id    *string
		check func(id string) (bool, error)
	}{
		{&o.Vpcid, c.vpc},
		{&o.Subnetid, c.subnet(envName)},
		{&o.PublicSubnetid, c.subnet(envName + "-public")},
		{&o.InternetGwid, c.internetGateway},
		{&o.RouteTable, c.routeTable},
		{&o.PublicRouteTable, c.routeTable},
		{&o.SecurityGroupid, c.securityGroup},
		{&o.CPSecurityGroupid, c.securityGroup},
		{&o.WorkerSecurityGroupid, c.securityGroup},
		{&o.NatGatewayid, c.natGateway},
	}
	for _, chk := range checks {
		if *chk.id == "" {
			continue
		}
		exists, err := chk.check(*chk.id)
		if err != nil {
			return nil, err
		}
		if !exists {
			p.log.Info("%s is already deleted", *chk.id)
			*chk.id = ""
		}
	}

	// Create allocates the Elastic IP for the NAT Gateway, so the IP is
	// released only when the recorded NAT Gateway, which passed the check
	// above, uses it. Otherwise it is left in place.
	if o.EIPAllocationid != "" && !slices.Contains(c.natAllocationIDs, o.EIPAllocationid) {
		p.log.Warning("Elastic IP %s is not used by the recorded NAT Gateway; it is not released", o.EIPAllocationid)
		o.EIPAllocationid = ""
	}

	c.vpcExists = o.Vpcid != ""
	for _, id := range recordedInstanceIDs(cache, cluster) {
		exists, err := c.instance(id)
		if err != nil {
			return nil, err
		}
		if exists {
			owned.instanceIDs = append(owned.instanceIDs, id)
		} else {
			p.log.Info("Instance %s is already terminated", id)
		}
	}

	if cluster != nil && cluster.LoadBalancerDNS != "" {
		nlb, err := p.findClusterNLB(envName, cache.Vpcid, cluster.LoadBalancerDNS)
		if err != nil {
			return nil, err
		}
		owned.nlb = nlb
	}

	// A recorded target group is the one to delete, whether or not a
	// listener attaches it to the load balancer: a create that failed
	// before its listener leaves it unattached.
	if tgArn != "" {
		lbArn := ""
		if owned.nlb != nil {
			lbArn = owned.nlb.LoadBalancerArn
			owned.nlb.TargetGroupArn = ""
		}
		exists, err := c.targetGroup(tgArn, lbArn)
		if err != nil {
			return nil, err
		}
		if !exists {
			p.log.Info("Target group %s is already deleted", tgArn)
		} else {
			if owned.nlb == nil {
				owned.nlb = &ClusterCache{}
			}
			owned.nlb.TargetGroupArn = tgArn
		}
	}

	return owned, nil
}

// ownershipCheck describes recorded resources one at a time and checks they
// belong to one environment.
type ownershipCheck struct {
	p *Provider
	// env is the environment name the cache file records.
	env string
	// vpcID is the VPC ID the cache file records.
	vpcID string
	// natAllocationIDs are the Elastic IP allocation IDs of the recorded NAT
	// Gateway, set once it passed the check.
	natAllocationIDs []string
	// vpcExists is set once the recorded VPC passed the check.
	vpcExists bool
	// rechecked is how long instance waited for EC2 to find instances.
	rechecked time.Duration
}

// match checks the Name tag of a described resource with nameOK and, when
// vpcID is not nil, that the resource is in the recorded VPC.
func (c *ownershipCheck) match(resource, id string, tags []types.Tag, nameOK func(string) bool, vpcID *string) error {
	fail := func(format string, args ...any) error {
		return &OwnershipError{Environment: c.env, Resource: resource, ID: id, Reason: fmt.Sprintf(format, args...)}
	}
	if c.env == "" {
		return fail("the cache file records no environment name")
	}
	name, ok := nameTagValue(tags)
	if !ok {
		return fail("it has no Name tag")
	}
	if !nameOK(name) {
		return fail("its Name tag is %q", name)
	}
	if vpcID != nil && aws.ToString(vpcID) != c.vpcID {
		return fail("it is in VPC %q, the cache file records VPC %q", aws.ToString(vpcID), c.vpcID)
	}
	return nil
}

// nameTagValue returns the value of the last Name tag in tags.
func nameTagValue(tags []types.Tag) (string, bool) {
	value, found := "", false
	for _, tag := range tags {
		if aws.ToString(tag.Key) == "Name" {
			value, found = aws.ToString(tag.Value), true
		}
	}
	return value, found
}

// nameIs returns a Name tag check that accepts only want.
func nameIs(want string) func(string) bool {
	return func(name string) bool { return name == want }
}

// instanceNameOK accepts the Name tags Create gives instances: the
// environment name for a single node, "<env>-<role>-<index>" for a cluster
// node.
func (c *ownershipCheck) instanceNameOK(name string) bool {
	if name == c.env {
		return true
	}
	node := regexp.MustCompile(`^` + regexp.QuoteMeta(c.env) + `-(control-plane|worker)-[0-9]+$`)
	return node.MatchString(name)
}

// notFound reports whether err carries the AWS error code for a resource
// that does not exist.
func notFound(err error, code string) bool {
	return strings.Contains(err.Error(), code)
}

func (c *ownershipCheck) vpc(id string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
	defer cancel()
	out, err := c.p.ec2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{id}})
	if err != nil {
		if notFound(err, "InvalidVpcID.NotFound") {
			return false, nil
		}
		return false, fmt.Errorf("error describing VPC %s: %w", id, err)
	}
	if len(out.Vpcs) == 0 {
		return false, nil
	}
	return true, c.match("VPC", id, out.Vpcs[0].Tags, nameIs(c.env), nil)
}

// subnet returns a check for a subnet whose Name tag is name.
func (c *ownershipCheck) subnet(name string) func(string) (bool, error) {
	return func(id string) (bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
		defer cancel()
		out, err := c.p.ec2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: []string{id}})
		if err != nil {
			if notFound(err, "InvalidSubnetID.NotFound") {
				return false, nil
			}
			return false, fmt.Errorf("error describing subnet %s: %w", id, err)
		}
		if len(out.Subnets) == 0 {
			return false, nil
		}
		sn := out.Subnets[0]
		return true, c.match("subnet", id, sn.Tags, nameIs(name), sn.VpcId)
	}
}

// internetGateway checks the Name tag and that the gateway is detached or
// attached only to the recorded VPC.
func (c *ownershipCheck) internetGateway(id string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
	defer cancel()
	out, err := c.p.ec2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []string{id}})
	if err != nil {
		if notFound(err, "InvalidInternetGatewayID.NotFound") {
			return false, nil
		}
		return false, fmt.Errorf("error describing Internet Gateway %s: %w", id, err)
	}
	if len(out.InternetGateways) == 0 {
		return false, nil
	}
	igw := out.InternetGateways[0]
	if err := c.match("Internet Gateway", id, igw.Tags, nameIs(c.env), nil); err != nil {
		return true, err
	}
	for _, attachment := range igw.Attachments {
		if err := c.match("Internet Gateway", id, igw.Tags, nameIs(c.env), attachment.VpcId); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (c *ownershipCheck) routeTable(id string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
	defer cancel()
	out, err := c.p.ec2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{RouteTableIds: []string{id}})
	if err != nil {
		if notFound(err, "InvalidRouteTableID.NotFound") {
			return false, nil
		}
		return false, fmt.Errorf("error describing route table %s: %w", id, err)
	}
	if len(out.RouteTables) == 0 {
		return false, nil
	}
	rt := out.RouteTables[0]
	return true, c.match("route table", id, rt.Tags, nameIs(c.env), rt.VpcId)
}

func (c *ownershipCheck) securityGroup(id string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
	defer cancel()
	out, err := c.p.ec2.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: []string{id}})
	if err != nil {
		if notFound(err, "InvalidGroup.NotFound") {
			return false, nil
		}
		return false, fmt.Errorf("error describing security group %s: %w", id, err)
	}
	if len(out.SecurityGroups) == 0 {
		return false, nil
	}
	sg := out.SecurityGroups[0]
	return true, c.match("security group", id, sg.Tags, nameIs(c.env), sg.VpcId)
}

func (c *ownershipCheck) natGateway(id string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
	defer cancel()
	out, err := c.p.ec2.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{NatGatewayIds: []string{id}})
	if err != nil {
		if notFound(err, "NatGatewayNotFound") {
			return false, nil
		}
		return false, fmt.Errorf("error describing NAT Gateway %s: %w", id, err)
	}
	if len(out.NatGateways) == 0 {
		return false, nil
	}
	nat := out.NatGateways[0]
	err = c.match("NAT Gateway", id, nat.Tags, nameIs(c.env), nat.VpcId)
	// EC2 reports a deleted NAT Gateway with its tags, VPC and addresses for
	// about an hour. A delete that failed after the gateway was gone left its
	// Elastic IP, so a deleted gateway that passes the check still names the
	// IP to release. A deleted gateway counts as gone either way.
	deleted := nat.State == types.NatGatewayStateDeleted
	if err != nil {
		if deleted {
			return false, nil
		}
		return true, err
	}
	for _, address := range nat.NatGatewayAddresses {
		if address.AllocationId != nil {
			c.natAllocationIDs = append(c.natAllocationIDs, aws.ToString(address.AllocationId))
		}
	}
	return !deleted, nil
}

// targetGroup checks the recorded target group: its name is the one Create
// gives it, it is in the recorded VPC, and no load balancer other than
// lbArn, the recorded one, uses it. ELBv2 target group names are unique in
// an account and region.
func (c *ownershipCheck) targetGroup(arn, lbArn string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()
	out, err := c.p.elbv2.DescribeTargetGroups(ctx, &elasticloadbalancingv2.DescribeTargetGroupsInput{
		TargetGroupArns: []string{arn},
	})
	if err != nil {
		if isTargetGroupNotFoundError(err.Error()) {
			return false, nil
		}
		return false, fmt.Errorf("error describing target group %s: %w", arn, err)
	}
	if len(out.TargetGroups) == 0 {
		return false, nil
	}
	tg := out.TargetGroups[0]
	fail := func(format string, args ...any) error {
		return &OwnershipError{Environment: c.env, Resource: "target group", ID: arn, Reason: fmt.Sprintf(format, args...)}
	}
	if c.env == "" {
		return true, fail("the cache file records no environment name")
	}
	if name := aws.ToString(tg.TargetGroupName); name != targetGroupName(c.env) {
		return true, fail("its name is %q", name)
	}
	if vpcID := aws.ToString(tg.VpcId); vpcID != c.vpcID {
		return true, fail("it is in VPC %q, the cache file records VPC %q", vpcID, c.vpcID)
	}
	for _, used := range tg.LoadBalancerArns {
		if used != lbArn {
			return true, fail("load balancer %s uses it", used)
		}
	}
	return true, nil
}

// instance treats a terminated instance as gone. EC2 can also answer
// NotFound for an instance launched moments ago, and Delete leaves an
// instance it takes for gone running, so instance asks again until it has
// waited instanceRecheckTimeout in all, for the recorded instances together.
// It does not wait when the recorded VPC is gone, because EC2 keeps a VPC
// that has an instance in it. The wait is in vain only when the VPC outlived
// its instances by the hour or so for which EC2 describes terminated ones.
func (c *ownershipCheck) instance(id string) (bool, error) {
	inst, err := c.p.describeInstance(id)
	for delay := instanceRecheckDelay; inst == nil && err == nil && c.vpcExists && c.rechecked < instanceRecheckTimeout; delay = min(2*delay, maxRetryDelay) {
		c.p.log.Info("Instance %s not found in VPC %s, asking again in %v", id, c.vpcID, delay)
		c.p.sleep(delay)
		c.rechecked += delay
		inst, err = c.p.describeInstance(id)
	}
	if err != nil {
		return false, fmt.Errorf("error describing instance %s: %w", id, err)
	}
	if inst == nil || (inst.State != nil && inst.State.Name == types.InstanceStateNameTerminated) {
		return false, nil
	}
	return true, c.match("instance", id, inst.Tags, c.instanceNameOK, inst.VpcId)
}

// describeInstance returns the instance id, or nil when EC2 does not find it.
func (p *Provider) describeInstance(id string) (*types.Instance, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
	defer cancel()
	out, err := p.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if err != nil {
		if notFound(err, "InvalidInstanceID.NotFound") {
			return nil, nil
		}
		return nil, err
	}
	for _, reservation := range out.Reservations {
		for i := range reservation.Instances {
			if aws.ToString(reservation.Instances[i].InstanceId) == id {
				return &reservation.Instances[i], nil
			}
		}
	}
	return nil, nil
}

// findClusterNLB looks up the load balancer the cache file records for a
// cluster: the one named nlbName(envName) whose DNS name is lbDNS. It returns
// nil when that load balancer is gone, and an *OwnershipError when it is not
// in vpcID. The target group it returns is the one named
// targetGroupName(envName), in vpcID, and attached to the load balancer;
// other target groups are left alone. It makes no request that changes a
// resource.
func (p *Provider) findClusterNLB(envName, vpcID, lbDNS string) (*ClusterCache, error) {
	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	lbName := nlbName(envName)
	out, err := p.elbv2.DescribeLoadBalancers(ctx, &elasticloadbalancingv2.DescribeLoadBalancersInput{
		Names: []string{lbName},
	})
	if err != nil {
		if isNLBNotFoundError(err.Error()) {
			p.log.Info("No load balancers found for %s, nothing to delete", lbName)
			return nil, nil
		}
		return nil, fmt.Errorf("error describing load balancers: %w", err)
	}

	for _, lb := range out.LoadBalancers {
		if aws.ToString(lb.DNSName) != lbDNS {
			continue
		}
		lbArn := aws.ToString(lb.LoadBalancerArn)
		if aws.ToString(lb.VpcId) != vpcID {
			return nil, &OwnershipError{
				Environment: envName, Resource: "load balancer", ID: lbArn,
				Reason: fmt.Sprintf("it is in VPC %q, the cache file records VPC %q", aws.ToString(lb.VpcId), vpcID),
			}
		}
		nlb := &ClusterCache{LoadBalancerArn: lbArn, LoadBalancerDNS: lbDNS}

		tgOut, err := p.elbv2.DescribeTargetGroups(ctx, &elasticloadbalancingv2.DescribeTargetGroupsInput{
			LoadBalancerArn: lb.LoadBalancerArn,
		})
		if err != nil {
			if isNLBNotFoundError(err.Error()) {
				return nil, nil
			}
			if isTargetGroupNotFoundError(err.Error()) {
				return nlb, nil
			}
			return nil, fmt.Errorf("error describing target groups of load balancer %s: %w", lbArn, err)
		}
		tgName := targetGroupName(envName)
		for _, tg := range tgOut.TargetGroups {
			if aws.ToString(tg.TargetGroupName) == tgName &&
				aws.ToString(tg.VpcId) == vpcID &&
				slices.Contains(tg.LoadBalancerArns, lbArn) {
				nlb.TargetGroupArn = aws.ToString(tg.TargetGroupArn)
				break
			}
		}
		return nlb, nil
	}

	return nil, nil
}
