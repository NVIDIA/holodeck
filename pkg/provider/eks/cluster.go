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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const (
	// iamPropagationTimeout bounds the retries of a create that EKS refuses
	// because the role it passes, created seconds before, is not assumable
	// yet.
	iamPropagationTimeout = 2 * time.Minute
	// iamPropagationInterval is the delay between two of those retries.
	iamPropagationInterval = 10 * time.Second
)

// createCluster creates the EKS control plane in st's subnets and waits
// until it is ACTIVE. The API endpoint is public, allowed only to the
// caller's IP and spec.eks.endpointAccessCidrs, and private, so the nodes
// reach it inside the VPC. When EKS refuses a zone, the subnets move once to
// the zones it names. The cluster name goes into st, and st into the cache
// file (intend), before CreateCluster is called, so a cluster that the call
// made although it returned an error, or made while the process was killed,
// is recorded. When the call reports that the name is taken, the name is
// dropped again: that cluster is not this create's, and a teardown must not
// touch it. The ARN goes in as soon as CreateCluster returns (checkpoint),
// the endpoint and the resolved Kubernetes version once it is ACTIVE.
func (p *Provider) createCluster(ctx context.Context, st *v1alpha1.EKSStatus) error {
	if err := p.createActiveCluster(ctx, st); err != nil {
		return fmt.Errorf("create cluster: %w", err)
	}
	return nil
}

func (p *Provider) createActiveCluster(ctx context.Context, st *v1alpha1.EKSStatus) error {
	caller, err := p.callerCIDR()
	if err != nil {
		return fmt.Errorf("detect caller public IP for the API allowlist: %w", err)
	}
	in := p.clusterInput(st, caller)
	if err := p.intend(st, "cluster "+p.clusterName, func() { st.ClusterName = p.clusterName }); err != nil {
		return err
	}
	out, err := p.createClusterRetryingIAM(ctx, in)
	var unsupported *ekstypes.UnsupportedAvailabilityZoneException
	if errors.As(err, &unsupported) {
		p.log.Info("EKS refused a zone of cluster %s (%s); moving the subnets to zones it supports",
			p.clusterName, unsupported.ErrorMessage())
		if err := p.moveToValidZones(ctx, st, unsupported.ValidZones); err != nil {
			return err
		}
		in.ResourcesVpcConfig.SubnetIds = slices.Clone(st.SubnetIDs)
		// The SDK wrote the refused call's idempotency token into in; the
		// subnets differ now, so the retry gets a new one.
		in.ClientRequestToken = nil
		out, err = p.createClusterRetryingIAM(ctx, in)
	}
	var taken *ekstypes.ResourceInUseException
	if errors.As(err, &taken) {
		st.ClusterName = ""
	}
	if err != nil {
		return err
	}
	st.ClusterARN = aws.ToString(out.Cluster.Arn)
	if err := p.checkpoint(st, "cluster "+p.clusterName); err != nil {
		return err
	}
	p.log.Info("Created EKS cluster %s; waiting for it to be active", p.clusterName)

	active, err := awseks.NewClusterActiveWaiter(p.eks, func(o *awseks.ClusterActiveWaiterOptions) {
		if p.waiterDelay > 0 {
			o.MinDelay, o.MaxDelay = p.waiterDelay, p.waiterDelay
		}
	}).WaitForOutput(ctx, &awseks.DescribeClusterInput{Name: aws.String(p.clusterName)}, WaitTimeout)
	if err != nil {
		return fmt.Errorf("wait for cluster %s to be active: %w", p.clusterName, err)
	}
	st.Endpoint = aws.ToString(active.Cluster.Endpoint)
	st.KubernetesVersion = aws.ToString(active.Cluster.Version)
	return nil
}

// clusterInput returns the CreateCluster input for st's subnets with caller
// first on the endpoint allowlist.
func (p *Provider) clusterInput(st *v1alpha1.EKSStatus, caller string) *awseks.CreateClusterInput {
	cidrs := []string{caller}
	for _, c := range p.env.Spec.EKS.EndpointAccessCIDRs {
		if !slices.Contains(cidrs, c) {
			cidrs = append(cidrs, c)
		}
	}
	in := &awseks.CreateClusterInput{
		Name:    aws.String(p.clusterName),
		RoleArn: aws.String(p.clusterRoleARN),
		ResourcesVpcConfig: &ekstypes.VpcConfigRequest{
			SubnetIds:             slices.Clone(st.SubnetIDs),
			EndpointPublicAccess:  aws.Bool(true),
			EndpointPrivateAccess: aws.Bool(true),
			PublicAccessCidrs:     cidrs,
		},
		AccessConfig: &ekstypes.CreateAccessConfigRequest{
			AuthenticationMode:                      ekstypes.AuthenticationModeApiAndConfigMap,
			BootstrapClusterCreatorAdminPermissions: aws.Bool(true),
		},
		Tags: p.tagMap(),
	}
	if v := p.env.Spec.EKS.KubernetesVersion; v != "" {
		in.Version = aws.String(v)
	}
	return in
}

// createClusterRetryingIAM calls CreateCluster, retrying while the cluster
// role is not assumable yet.
func (p *Provider) createClusterRetryingIAM(ctx context.Context, in *awseks.CreateClusterInput) (*awseks.CreateClusterOutput, error) {
	return retryIAMPropagation(ctx, p, p.clusterRoleARN, func() (*awseks.CreateClusterOutput, error) {
		return p.eks.CreateCluster(ctx, in)
	})
}

// moveToValidZones answers an UnsupportedAvailabilityZoneException: it
// selects two of the valid zones that offer every requested instance type
// and moves st's subnets there.
func (p *Provider) moveToValidZones(ctx context.Context, st *v1alpha1.EKSStatus, valid []string) error {
	// selectZones reads nil as any zone; EKS naming none means none.
	if valid == nil {
		valid = []string{}
	}
	zones, err := p.selectZones(ctx, valid)
	var tooFew *tooFewZonesError
	if errors.As(err, &tooFew) {
		listed := strings.Join(valid, ", ")
		if listed == "" {
			listed = "none"
		}
		return fmt.Errorf("%w and support EKS (valid zones: %s)", err, listed)
	}
	if err != nil {
		return fmt.Errorf("reselect zones: %w", err)
	}
	if err := p.replaceSubnets(ctx, st, zones); err != nil {
		return fmt.Errorf("replace subnets: %w", err)
	}
	return nil
}

// replaceSubnets deletes st's subnets, each disassociated from
// st.RouteTableID first, then creates new ones in zones (createSubnets). A
// subnet leaves st.SubnetIDs only once it is deleted. No cluster exists yet,
// so nothing uses the subnets.
func (p *Provider) replaceSubnets(ctx context.Context, st *v1alpha1.EKSStatus, zones []string) error {
	out, err := p.ec2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{RouteTableIds: []string{st.RouteTableID}})
	if err != nil {
		return fmt.Errorf("describe route table %s: %w", st.RouteTableID, err)
	}
	// Copy the association IDs out first: the slices may share their arrays
	// with the client's state.
	associations := map[string]string{}
	for _, rt := range out.RouteTables {
		for _, a := range rt.Associations {
			if subnet := aws.ToString(a.SubnetId); subnet != "" {
				associations[subnet] = aws.ToString(a.RouteTableAssociationId)
			}
		}
	}
	for _, id := range slices.Clone(st.SubnetIDs) {
		if assoc, ok := associations[id]; ok {
			if _, err := p.ec2.DisassociateRouteTable(ctx, &ec2.DisassociateRouteTableInput{
				AssociationId: aws.String(assoc),
			}); err != nil {
				return fmt.Errorf("disassociate route table %s from %s: %w", st.RouteTableID, id, err)
			}
		}
		if _, err := p.ec2.DeleteSubnet(ctx, &ec2.DeleteSubnetInput{SubnetId: aws.String(id)}); err != nil {
			return fmt.Errorf("delete subnet %s: %w", id, err)
		}
		st.SubnetIDs = slices.DeleteFunc(st.SubnetIDs, func(s string) bool { return s == id })
		p.log.Info("Deleted subnet %s", id)
	}
	return p.createSubnets(ctx, st, zones)
}

// retryIAMPropagation calls create until it succeeds, fails with anything
// but an IAM propagation delay of roleARN (isIAMPropagation), or
// iamPropagationTimeout has passed since the first call; it waits
// iamPropagationInterval between calls. When ctx ends during a wait, it
// returns "wait to retry: <ctx's error>" and calls create no more.
func retryIAMPropagation[T any](ctx context.Context, p *Provider, roleARN string, create func() (T, error)) (T, error) {
	start := p.now()
	for {
		out, err := create()
		if err == nil || !isIAMPropagation(err, roleARN) || p.now().Sub(start) >= iamPropagationTimeout {
			return out, err
		}
		p.log.Info("IAM role %s is not assumable yet; retrying in %s", roleARN, iamPropagationInterval)
		if err := p.sleep(ctx, iamPropagationInterval); err != nil {
			var zero T
			return zero, fmt.Errorf("wait to retry: %w", err)
		}
	}
}

// isIAMPropagation reports whether err is EKS refusing roleARN because IAM
// has not propagated it yet: an InvalidParameterException whose message
// names the role ARN.
func isIAMPropagation(err error, roleARN string) bool {
	var invalid *ekstypes.InvalidParameterException
	return roleARN != "" && errors.As(err, &invalid) && strings.Contains(invalid.ErrorMessage(), roleARN)
}

// tagMap returns the standard tags as an EKS tag map.
func (p *Provider) tagMap() map[string]string {
	std := p.standardTags()
	tags := make(map[string]string, len(std))
	for _, t := range std {
		tags[t.Key] = t.Value
	}
	return tags
}
