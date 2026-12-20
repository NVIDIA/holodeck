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

package cleanup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// The tags that tie a resource to the environment and the run that made
// it, compared in this order: every resource holodeck makes carries them
// with the values of its VPC.
var identityTags = []string{"Project", tagRepository, tagWorkflow, tagRunID, tagRunAttempt, "GitHubJob"}

// tagsPerDescribe is the most resources one ELB DescribeTags call takes.
const tagsPerDescribe = 20

// VPCOwnershipError is the refusal to delete a VPC that is not proven to
// be, with everything its cleanup would write to, a holodeck environment
// in the caller's account and the cleaner's region. Problems says why, one
// entry per resource or check.
type VPCOwnershipError struct {
	VpcID    string
	Problems []string
}

func (e *VPCOwnershipError) Error() string {
	return fmt.Sprintf("vpc %s was not deleted: %s", e.VpcID, strings.Join(e.Problems, "; "))
}

func refuse(vpcID, format string, a ...any) error {
	return &VPCOwnershipError{VpcID: vpcID, Problems: []string{fmt.Sprintf(format, a...)}}
}

// vpcScope is what a cleanup of one VPC verified before its first write:
// the resources it may write to, by kind. A write to anything else is
// refused (scoped).
type vpcScope struct {
	vpc, account, region string
	// identity holds the VPC's values of identityTags.
	identity map[string]string
	// clusterNames are the clusters whose Kubernetes-made resources the
	// VPC may hold: its verified EKS clusters and its Name, which a
	// holodeck EKS cluster takes.
	clusterNames []string
	clusters     []eksCluster

	subnets, routeTables, associations, gateways, groups, instances map[string]bool
	loadBalancers, listeners, targetGroups, classicLoadBalancers    map[string]bool
	eksClusters, nodegroups, roles                                  map[string]bool
	// mainRouteTable and defaultGroup are AWS's own, kept with the VPC.
	mainRouteTable, defaultGroup string

	problems []string
}

func (s *vpcScope) problem(format string, a ...any) {
	s.problems = append(s.problems, fmt.Sprintf(format, a...))
}

// tag is a tag of any service, for the checks below.
type tag struct{ key, value string }

func ec2Tags(tags []ec2types.Tag) []tag {
	out := make([]tag, 0, len(tags))
	for _, t := range tags {
		out = append(out, tag{aws.ToString(t.Key), aws.ToString(t.Value)})
	}
	return out
}

func mapTags(tags map[string]string) []tag {
	out := make([]tag, 0, len(tags))
	for k, v := range tags {
		out = append(out, tag{k, v})
	}
	return out
}

// tagMap returns tags as a map and the keys set more than once, sorted.
func tagMap(tags []tag) (map[string]string, []string) {
	m := make(map[string]string, len(tags))
	var twice []string
	for _, t := range tags {
		if _, ok := m[t.key]; ok && !slices.Contains(twice, t.key) {
			twice = append(twice, t.key)
		}
		m[t.key] = t.value
	}
	slices.Sort(twice)
	return m, twice
}

// checkOwner records a problem unless owner is the scope's account.
func (s *vpcScope) checkOwner(kind, id string, owner *string) bool {
	if aws.ToString(owner) != s.account {
		s.problem("%s %s: owner account is %q, not %q", kind, id, aws.ToString(owner), s.account)
		return false
	}
	return true
}

// checkTags records a problem unless tags name each key once and carry the
// VPC's identity, or, when derived, mark the resource as made for one of
// the scope's clusters.
func (s *vpcScope) checkTags(kind, id string, tags []tag, derived bool) bool {
	m, twice := tagMap(tags)
	if len(twice) > 0 {
		s.problem("%s %s: tag %s is set twice", kind, id, twice[0])
		return false
	}
	if derived && s.clusterMade(m) {
		return true
	}
	for _, k := range identityTags {
		if m[k] != s.identity[k] {
			s.problem("%s %s: tag %s is %q, not %q", kind, id, k, m[k], s.identity[k])
			return false
		}
	}
	return true
}

// clusterMade reports whether tags mark a resource as made by Kubernetes
// or EKS for one of the scope's clusters: owned by it, not shared.
func (s *vpcScope) clusterMade(tags map[string]string) bool {
	for _, c := range s.clusterNames {
		if tags[clusterTagPrefix+c] == "owned" || tags["eks:cluster-name"] == c ||
			tags["aws:eks:cluster-name"] == c || tags["elbv2.k8s.aws/cluster"] == c {
			return true
		}
	}
	return false
}

// checkARN records a problem unless a is an ARN of the scope's account and
// region.
func (s *vpcScope) checkARN(kind, id, a string) bool {
	parsed, ok := parseARN(a)
	switch {
	case !ok:
		s.problem("%s %s: ARN %q is malformed", kind, id, a)
	case parsed.account != s.account:
		s.problem("%s %s: ARN is in account %q, not %q", kind, id, parsed.account, s.account)
	case parsed.region != s.region:
		s.problem("%s %s: ARN is in region %q, not %q", kind, id, parsed.region, s.region)
	default:
		return true
	}
	return false
}

// arnFields are the fields of an ARN the checks read.
type arnFields struct{ region, account string }

// parseARN splits a, arn:<partition>:<service>:<region>:<account>:<resource>,
// and reports whether it has that form.
func parseARN(a string) (arnFields, bool) {
	parts := strings.SplitN(a, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[1] == "" || parts[2] == "" || parts[5] == "" {
		return arnFields{}, false
	}
	return arnFields{region: parts[3], account: parts[4]}, true
}

// callerAccount returns the account of the cleaner's credentials, which
// must be the pinned one when WithAccount set it.
func (c *Cleaner) callerAccount(ctx context.Context, vpcID string) (string, error) {
	client := c.sts
	if client == nil {
		cfg, err := internalaws.LoadConfig(ctx, c.log, c.region)
		if err != nil {
			return "", refuse(vpcID, "load AWS config: %v", err)
		}
		client = sts.NewFromConfig(cfg)
	}
	account, err := internalaws.CallerAccount(ctx, client)
	if err != nil {
		return "", refuse(vpcID, "%v", err)
	}
	if c.account != "" && account != c.account {
		return "", refuse(vpcID, "credentials are for account %q, not %q", account, c.account)
	}
	return account, nil
}

// checkVPC verifies that vpcID is a holodeck VPC of the caller's account,
// with a region set, and returns its scope, still empty, and its tags. A
// VPC that DescribeVpcs does not find gives a nil scope and no error: it is
// already gone.
func (c *Cleaner) checkVPC(ctx context.Context, vpcID string) (*vpcScope, map[string]string, error) {
	if c.region == "" {
		return nil, nil, refuse(vpcID, "no region set")
	}
	account, err := c.callerAccount(ctx, vpcID)
	if err != nil {
		return nil, nil, err
	}
	out, err := c.ec2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{vpcID}})
	if isVPCNotFound(err) {
		c.log.Info("VPC %s is not in account %s in region %s: nothing to delete", vpcID, account, c.region)
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, refuse(vpcID, "describe vpc: %v", err)
	}
	if len(out.Vpcs) != 1 || aws.ToString(out.Vpcs[0].VpcId) != vpcID {
		return nil, nil, refuse(vpcID, "describe vpc: %d vpcs returned", len(out.Vpcs))
	}
	vpc := out.Vpcs[0]
	s := &vpcScope{vpc: vpcID, account: account, region: c.region, identity: map[string]string{}}
	tags, twice := tagMap(ec2Tags(vpc.Tags))
	switch {
	case !s.checkOwner("vpc", vpcID, vpc.OwnerId):
	case len(twice) > 0:
		s.problem("vpc %s: tag %s is set twice", vpcID, twice[0])
	case tags["Project"] != "holodeck":
		s.problem("vpc %s: tag Project is %q, not %q", vpcID, tags["Project"], "holodeck")
	case tags["Name"] == "":
		s.problem("vpc %s: tag Name is not set", vpcID)
	}
	if len(s.problems) > 0 {
		return nil, nil, &VPCOwnershipError{VpcID: vpcID, Problems: s.problems}
	}
	for _, k := range identityTags {
		s.identity[k] = tags[k]
	}
	s.clusterNames = []string{tags["Name"]}
	return s, tags, nil
}

// isVPCNotFound reports whether err says that the VPC does not exist.
func isVPCNotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == "InvalidVpcID.NotFound"
	}
	return err != nil && strings.Contains(err.Error(), "InvalidVpcID.NotFound")
}

// inventory reads everything in s's VPC that the cleanup writes to and
// verifies each: its account, its region, and its tags, which carry the
// VPC's identity or, for what Kubernetes and EKS make, name one of its
// clusters. An API error is returned as it is; any resource that fails a
// check makes a VPCOwnershipError naming every such resource.
func (c *Cleaner) inventory(ctx context.Context, s *vpcScope) error {
	if err := c.inventoryEKS(ctx, s); err != nil {
		return fmt.Errorf("find and tear down eks clusters in %s: %w", s.vpc, err)
	}
	for _, step := range []func(context.Context, *vpcScope) error{
		c.inventoryRoles, c.inventorySubnets, c.inventoryRouteTables, c.inventoryGateways,
		c.inventoryGroups, c.inventoryInstances, c.inventoryInterfaces,
		c.inventoryLoadBalancers, c.inventoryClassicLoadBalancers,
	} {
		if err := step(ctx, s); err != nil {
			return fmt.Errorf("inventory of vpc %s: %w", s.vpc, err)
		}
	}
	if len(s.problems) > 0 {
		slices.Sort(s.problems)
		return &VPCOwnershipError{VpcID: s.vpc, Problems: s.problems}
	}
	return nil
}

func (c *Cleaner) inventoryEKS(ctx context.Context, s *vpcScope) error {
	clusters, err := c.findEKSClustersInVPC(ctx, s.vpc)
	if err != nil {
		return err
	}
	s.clusters = clusters
	s.eksClusters, s.nodegroups = map[string]bool{}, map[string]bool{}
	for _, cl := range clusters {
		name := cl.status.ClusterName
		if !s.checkARN("eks cluster", name, cl.arn) || !s.checkTags("eks cluster", name, mapTags(cl.tags), false) {
			continue
		}
		s.eksClusters[name] = true
		if !slices.Contains(s.clusterNames, name) {
			s.clusterNames = append(s.clusterNames, name)
		}
		for _, ng := range cl.nodegroups {
			id := name + "/" + ng.name
			if s.checkARN("node group", id, ng.arn) && s.checkTags("node group", id, mapTags(ng.tags), false) {
				s.nodegroups[id] = true
			}
		}
	}
	return nil
}

// inventoryRoles verifies the /holodeck/ roles of the verified clusters:
// each must be of the caller's account and tagged for its cluster. A role
// that is already gone is left out: its teardown finds it gone.
func (c *Cleaner) inventoryRoles(ctx context.Context, s *vpcScope) error {
	s.roles = map[string]bool{}
	for _, cl := range s.clusters {
		name := cl.status.ClusterName
		if !s.eksClusters[name] {
			continue
		}
		for _, role := range append([]string{cl.status.ClusterRoleName, cl.status.NodeRoleName}, cl.extraRoles...) {
			if role == "" || s.roles[role] {
				continue
			}
			out, err := c.iam.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(role)})
			if isIAMNotFound(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("get role %s: %w", role, err)
			}
			if out.Role == nil {
				s.problem("iam role %s: not described", role)
				continue
			}
			parsed, ok := parseARN(aws.ToString(out.Role.Arn))
			if !ok || parsed.account != s.account {
				s.problem("iam role %s: ARN %q is not in account %q", role, aws.ToString(out.Role.Arn), s.account)
				continue
			}
			tags := make([]tag, 0, len(out.Role.Tags))
			for _, t := range out.Role.Tags {
				tags = append(tags, tag{aws.ToString(t.Key), aws.ToString(t.Value)})
			}
			m, twice := tagMap(tags)
			switch {
			case len(twice) > 0:
				s.problem("iam role %s: tag %s is set twice", role, twice[0])
			case m[eksRoleTagCluster] != name:
				s.problem("iam role %s: tag %s is %q, not %q", role, eksRoleTagCluster, m[eksRoleTagCluster], name)
			default:
				s.roles[role] = true
			}
		}
	}
	return nil
}

func (c *Cleaner) inventorySubnets(ctx context.Context, s *vpcScope) error {
	s.subnets = map[string]bool{}
	p := ec2.NewDescribeSubnetsPaginator(c.ec2, &ec2.DescribeSubnetsInput{Filters: vpcFilter(s.vpc)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe subnets: %w", err)
		}
		for _, sn := range page.Subnets {
			id := aws.ToString(sn.SubnetId)
			az := aws.ToString(sn.AvailabilityZone)
			ok := s.checkOwner("subnet", id, sn.OwnerId)
			if ok && (!strings.HasPrefix(az, s.region) || len(az) == len(s.region)) {
				s.problem("subnet %s: availability zone %q is not in region %s", id, az, s.region)
				ok = false
			}
			if ok && s.checkTags("subnet", id, ec2Tags(sn.Tags), false) {
				s.subnets[id] = true
			}
		}
	}
	return nil
}

func (c *Cleaner) inventoryRouteTables(ctx context.Context, s *vpcScope) error {
	s.routeTables, s.associations = map[string]bool{}, map[string]bool{}
	p := ec2.NewDescribeRouteTablesPaginator(c.ec2, &ec2.DescribeRouteTablesInput{Filters: vpcFilter(s.vpc)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe route tables: %w", err)
		}
		for _, rt := range page.RouteTables {
			id := aws.ToString(rt.RouteTableId)
			if !s.checkOwner("route table", id, rt.OwnerId) {
				continue
			}
			if slices.ContainsFunc(rt.Associations, func(a ec2types.RouteTableAssociation) bool { return aws.ToBool(a.Main) }) {
				s.mainRouteTable = id
				continue
			}
			if !s.checkTags("route table", id, ec2Tags(rt.Tags), false) {
				continue
			}
			s.routeTables[id] = true
			for _, a := range rt.Associations {
				if assoc := aws.ToString(a.RouteTableAssociationId); assoc != "" {
					s.associations[assoc] = true
				}
			}
		}
	}
	return nil
}

func (c *Cleaner) inventoryGateways(ctx context.Context, s *vpcScope) error {
	s.gateways = map[string]bool{}
	p := ec2.NewDescribeInternetGatewaysPaginator(c.ec2, &ec2.DescribeInternetGatewaysInput{
		Filters: []ec2types.Filter{{Name: aws.String("attachment.vpc-id"), Values: []string{s.vpc}}},
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe internet gateways: %w", err)
		}
		for _, igw := range page.InternetGateways {
			id := aws.ToString(igw.InternetGatewayId)
			if s.checkOwner("internet gateway", id, igw.OwnerId) && s.checkTags("internet gateway", id, ec2Tags(igw.Tags), false) {
				s.gateways[id] = true
			}
		}
	}
	return nil
}

func (c *Cleaner) inventoryGroups(ctx context.Context, s *vpcScope) error {
	s.groups = map[string]bool{}
	p := ec2.NewDescribeSecurityGroupsPaginator(c.ec2, &ec2.DescribeSecurityGroupsInput{Filters: vpcFilter(s.vpc)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe security groups: %w", err)
		}
		for _, sg := range page.SecurityGroups {
			id := aws.ToString(sg.GroupId)
			if !s.checkOwner("security group", id, sg.OwnerId) {
				continue
			}
			if aws.ToString(sg.GroupName) == "default" {
				s.defaultGroup = id
				continue
			}
			if s.checkTags("security group", id, ec2Tags(sg.Tags), true) {
				s.groups[id] = true
			}
		}
	}
	return nil
}

func (c *Cleaner) inventoryInstances(ctx context.Context, s *vpcScope) error {
	s.instances = map[string]bool{}
	p := ec2.NewDescribeInstancesPaginator(c.ec2, &ec2.DescribeInstancesInput{Filters: []ec2types.Filter{
		{Name: aws.String("vpc-id"), Values: []string{s.vpc}},
		{Name: aws.String("instance-state-name"), Values: []string{"running", "stopped", "stopping", "pending", "shutting-down"}},
	}})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe instances: %w", err)
		}
		for _, r := range page.Reservations {
			for _, inst := range r.Instances {
				id := aws.ToString(inst.InstanceId)
				if s.checkOwner("instance", id, r.OwnerId) && s.checkTags("instance", id, ec2Tags(inst.Tags), true) {
					s.instances[id] = true
				}
			}
		}
	}
	return nil
}

// inventoryInterfaces checks the account of the network interfaces in the
// VPC. The cleanup writes to them only once their attachments are gone, so
// each write checks its interface again (scoped).
func (c *Cleaner) inventoryInterfaces(ctx context.Context, s *vpcScope) error {
	p := ec2.NewDescribeNetworkInterfacesPaginator(c.ec2, &ec2.DescribeNetworkInterfacesInput{Filters: vpcFilter(s.vpc)})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("describe network interfaces: %w", err)
		}
		for _, eni := range page.NetworkInterfaces {
			s.checkOwner("network interface", aws.ToString(eni.NetworkInterfaceId), eni.OwnerId)
		}
	}
	return nil
}

func (c *Cleaner) inventoryLoadBalancers(ctx context.Context, s *vpcScope) error {
	s.loadBalancers, s.listeners, s.targetGroups = map[string]bool{}, map[string]bool{}, map[string]bool{}
	arns, err := c.loadBalancersIn(ctx, s.vpc)
	if err != nil {
		return fmt.Errorf("describe load balancers: %w", err)
	}
	var tagged []string
	for _, a := range arns {
		if s.checkARN("load balancer", a, a) {
			tagged = append(tagged, a)
		}
	}
	tags, err := c.elbv2Tags(ctx, tagged)
	if err != nil {
		return err
	}
	for _, lb := range tagged {
		if !s.checkTags("load balancer", lb, tags[lb], true) {
			continue
		}
		s.loadBalancers[lb] = true
		listeners, err := c.elbv2.DescribeListeners(ctx, &elasticloadbalancingv2.DescribeListenersInput{LoadBalancerArn: aws.String(lb)})
		if err != nil {
			return fmt.Errorf("describe listeners of %s: %w", lb, err)
		}
		for _, l := range listeners.Listeners {
			if aws.ToString(l.LoadBalancerArn) == lb {
				s.listeners[aws.ToString(l.ListenerArn)] = true
			}
		}
		groups, err := c.elbv2.DescribeTargetGroups(ctx, &elasticloadbalancingv2.DescribeTargetGroupsInput{LoadBalancerArn: aws.String(lb)})
		if err != nil {
			return fmt.Errorf("describe target groups of %s: %w", lb, err)
		}
		var tgs []string
		for _, tg := range groups.TargetGroups {
			if a := aws.ToString(tg.TargetGroupArn); s.checkARN("target group", a, a) {
				tgs = append(tgs, a)
			}
		}
		tgTags, err := c.elbv2Tags(ctx, tgs)
		if err != nil {
			return err
		}
		for _, tg := range tgs {
			if s.checkTags("target group", tg, tgTags[tg], true) {
				s.targetGroups[tg] = true
			}
		}
	}
	return nil
}

// elbv2Tags returns the tags of each ELBv2 resource in arns.
func (c *Cleaner) elbv2Tags(ctx context.Context, arns []string) (map[string][]tag, error) {
	out := map[string][]tag{}
	for batch := range slices.Chunk(arns, tagsPerDescribe) {
		resp, err := c.elbv2.DescribeTags(ctx, &elasticloadbalancingv2.DescribeTagsInput{ResourceArns: batch})
		if err != nil {
			return nil, fmt.Errorf("describe tags of %s: %w", strings.Join(batch, ", "), err)
		}
		for _, d := range resp.TagDescriptions {
			a := aws.ToString(d.ResourceArn)
			if !slices.Contains(batch, a) {
				return nil, fmt.Errorf("describe tags: unexpected resource %s", a)
			}
			for _, t := range d.Tags {
				out[a] = append(out[a], tag{aws.ToString(t.Key), aws.ToString(t.Value)})
			}
		}
	}
	return out, nil
}

func (c *Cleaner) inventoryClassicLoadBalancers(ctx context.Context, s *vpcScope) error {
	s.classicLoadBalancers = map[string]bool{}
	names, err := c.classicLoadBalancersIn(ctx, s.vpc)
	if err != nil {
		return fmt.Errorf("describe classic load balancers: %w", err)
	}
	tags := map[string][]tag{}
	for batch := range slices.Chunk(names, tagsPerDescribe) {
		resp, err := c.elb.DescribeTags(ctx, &elasticloadbalancing.DescribeTagsInput{LoadBalancerNames: batch})
		if err != nil {
			return fmt.Errorf("describe tags of classic load balancers %s: %w", strings.Join(batch, ", "), err)
		}
		for _, d := range resp.TagDescriptions {
			name := aws.ToString(d.LoadBalancerName)
			if !slices.Contains(batch, name) {
				return fmt.Errorf("describe tags: unexpected classic load balancer %s", name)
			}
			for _, t := range d.Tags {
				tags[name] = append(tags[name], tag{aws.ToString(t.Key), aws.ToString(t.Value)})
			}
		}
	}
	for _, name := range names {
		if s.checkTags("classic load balancer", name, tags[name], true) {
			s.classicLoadBalancers[name] = true
		}
	}
	return nil
}
