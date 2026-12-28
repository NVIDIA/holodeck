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

package awsfake

import (
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"
	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// waiterDelay is the smallest delay the vendored SDK waiters accept.
// WaitForOutput only requires MinDelay <= MaxDelay (and replaces a MaxDelay
// <= 0 with 120s), and smithy-go's waiter.ComputeDelay rejects a zero MinDelay
// or MaxDelay ("minDelay must be greater than zero when computing Delay"), so
// one nanosecond is the floor.
const waiterDelay = time.Nanosecond

const testRoleARN = "arn:aws:iam::123456789012:role/holodeck/c1-eks-cluster"

func clusterWaiterDelay(o *eks.ClusterActiveWaiterOptions) {
	o.MinDelay, o.MaxDelay = waiterDelay, waiterDelay
}

func clusterDeletedWaiterDelay(o *eks.ClusterDeletedWaiterOptions) {
	o.MinDelay, o.MaxDelay = waiterDelay, waiterDelay
}

// createActiveCluster creates cluster name and describes it until it is
// ACTIVE, so node groups can be created on it.
func createActiveCluster(t *testing.T, f *Fake, name string) {
	t.Helper()
	_, err := f.EKS.CreateCluster(t.Context(), &eks.CreateClusterInput{
		Name:    aws.String(name),
		RoleArn: aws.String(testRoleARN),
	})
	require.NoError(t, err)
	require.NoError(t, eks.NewClusterActiveWaiter(f.EKS, clusterWaiterDelay).
		Wait(t.Context(), &eks.DescribeClusterInput{Name: aws.String(name)}, time.Second))
}

// TestFakeSatisfiesEKSInterfaces pins that the new fakes implement the
// internal/aws interfaces the eks provider and the cleaner take, and that New
// wires every client to the one shared Store. Mutation: give FakeEKS its own
// newStore() in New -> RED.
func TestFakeSatisfiesEKSInterfaces(t *testing.T) {
	var (
		_ internalaws.EKSClient           = (*FakeEKS)(nil)
		_ internalaws.IAMClient           = (*FakeIAM)(nil)
		_ internalaws.ServiceQuotasClient = (*FakeServiceQuotas)(nil)
		_ internalaws.ELBClient           = (*FakeELB)(nil)
		_ internalaws.EC2Client           = (*FakeEC2)(nil)
	)
	f := New()
	require.Same(t, f.Store, f.EKS.store)
	require.Same(t, f.Store, f.IAM.store)
	require.Same(t, f.Store, f.ServiceQuotas.store)
	require.Same(t, f.Store, f.ELB.store)
}

// TestFakeEKSClusterLifecycleWithSDKWaiters drives a cluster through the SDK's
// own waiters, which is how the provider and the cleaner wait.
// Mutation: DescribeCluster returns fmt.Errorf("ResourceNotFoundException")
// instead of the typed error -> the deleted waiter returns that error -> RED.
func TestFakeEKSClusterLifecycleWithSDKWaiters(t *testing.T) {
	ctx := t.Context()
	f := New()
	created := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	f.Store.SetClock(func() time.Time { return created })

	out, err := f.EKS.CreateCluster(ctx, &eks.CreateClusterInput{
		Name:    aws.String("c1"),
		RoleArn: aws.String(testRoleARN),
		ResourcesVpcConfig: &ekstypes.VpcConfigRequest{
			SubnetIds: []string{"subnet-a", "subnet-b"},
		},
		AccessConfig: &ekstypes.CreateAccessConfigRequest{
			AuthenticationMode: ekstypes.AuthenticationModeApiAndConfigMap,
		},
		Tags: map[string]string{"Project": "holodeck"},
	})
	require.NoError(t, err)
	require.Equal(t, ekstypes.ClusterStatusCreating, out.Cluster.Status)
	require.Equal(t, "arn:aws:eks:us-west-2:123456789012:cluster/c1", aws.ToString(out.Cluster.Arn))
	require.Equal(t, "1.37", aws.ToString(out.Cluster.Version))
	require.Equal(t, testRoleARN, aws.ToString(out.Cluster.RoleArn))
	require.Equal(t, created, aws.ToTime(out.Cluster.CreatedAt))
	require.Equal(t, []string{"subnet-a", "subnet-b"}, out.Cluster.ResourcesVpcConfig.SubnetIds)
	require.Equal(t, ekstypes.AuthenticationModeApiAndConfigMap, out.Cluster.AccessConfig.AuthenticationMode)
	require.Equal(t, map[string]string{"Project": "holodeck"}, out.Cluster.Tags)

	in := &eks.DescribeClusterInput{Name: aws.String("c1")}
	desc, err := f.EKS.DescribeCluster(ctx, in)
	require.NoError(t, err)
	require.Equal(t, ekstypes.ClusterStatusCreating, desc.Cluster.Status)
	require.Nil(t, desc.Cluster.Endpoint, "the endpoint appears once the cluster is ACTIVE")

	active, err := eks.NewClusterActiveWaiter(f.EKS, clusterWaiterDelay).WaitForOutput(ctx, in, time.Second)
	require.NoError(t, err)
	require.Equal(t, ekstypes.ClusterStatusActive, active.Cluster.Status)
	require.Equal(t, "https://c1.fake-eks.local", aws.ToString(active.Cluster.Endpoint))
	require.Equal(t, base64.StdEncoding.EncodeToString([]byte("fake-ca")),
		aws.ToString(active.Cluster.CertificateAuthority.Data))

	list, err := f.EKS.ListClusters(ctx, &eks.ListClustersInput{})
	require.NoError(t, err)
	require.Equal(t, []string{"c1"}, list.Clusters)

	del, err := f.EKS.DeleteCluster(ctx, &eks.DeleteClusterInput{Name: aws.String("c1")})
	require.NoError(t, err)
	require.Equal(t, ekstypes.ClusterStatusDeleting, del.Cluster.Status)
	require.NoError(t, eks.NewClusterDeletedWaiter(f.EKS, clusterDeletedWaiterDelay).Wait(ctx, in, time.Second))

	_, err = f.EKS.DescribeCluster(ctx, in)
	var notFound *ekstypes.ResourceNotFoundException
	require.ErrorAs(t, err, &notFound)
	require.EqualError(t, err, "ResourceNotFoundException: No cluster found for name: c1.")
	// Default transitions: one CREATING and one DELETING observation. The
	// describes are: CREATING, ACTIVE (active waiter), DELETING, gone (deleted
	// waiter), gone.
	require.Equal(t, 5, f.Store.CallsTo("DescribeCluster"))
	require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
}

// TestFakeEKSNodegroupLifecycleWithSDKWaiters is the node group counterpart.
// Mutation: DescribeNodegroup returns fmt.Errorf("ResourceNotFoundException")
// instead of the typed error -> the deleted waiter returns that error -> RED.
func TestFakeEKSNodegroupLifecycleWithSDKWaiters(t *testing.T) {
	ctx := t.Context()
	f := New()
	createActiveCluster(t, f, "c1")

	out, err := f.EKS.CreateNodegroup(ctx, &eks.CreateNodegroupInput{
		ClusterName:   aws.String("c1"),
		NodegroupName: aws.String("gpu"),
		NodeRole:      aws.String("arn:aws:iam::123456789012:role/holodeck/c1-eks-node"),
		Subnets:       []string{"subnet-a", "subnet-b"},
		InstanceTypes: []string{"g4dn.xlarge"},
		AmiType:       ekstypes.AMITypesAl2023X8664Nvidia,
		DiskSize:      aws.Int32(100),
		Labels:        map[string]string{"nvidia.com/gpu.present": "true"},
		ScalingConfig: &ekstypes.NodegroupScalingConfig{MinSize: aws.Int32(2), MaxSize: aws.Int32(2), DesiredSize: aws.Int32(2)},
	})
	require.NoError(t, err)
	ng := out.Nodegroup
	require.Equal(t, ekstypes.NodegroupStatusCreating, ng.Status)
	require.Regexp(t, `^arn:aws:eks:us-west-2:123456789012:nodegroup/c1/gpu/`, aws.ToString(ng.NodegroupArn))
	require.Equal(t, "c1", aws.ToString(ng.ClusterName))
	require.Equal(t, ekstypes.AMITypesAl2023X8664Nvidia, ng.AmiType)
	require.Equal(t, []string{"g4dn.xlarge"}, ng.InstanceTypes)
	require.Equal(t, int32(2), aws.ToInt32(ng.ScalingConfig.DesiredSize))

	in := &eks.DescribeNodegroupInput{ClusterName: aws.String("c1"), NodegroupName: aws.String("gpu")}
	desc, err := f.EKS.DescribeNodegroup(ctx, in)
	require.NoError(t, err)
	require.Equal(t, ekstypes.NodegroupStatusCreating, desc.Nodegroup.Status)

	active, err := eks.NewNodegroupActiveWaiter(f.EKS, func(o *eks.NodegroupActiveWaiterOptions) {
		o.MinDelay, o.MaxDelay = waiterDelay, waiterDelay
	}).WaitForOutput(ctx, in, time.Second)
	require.NoError(t, err)
	require.Equal(t, ekstypes.NodegroupStatusActive, active.Nodegroup.Status)

	list, err := f.EKS.ListNodegroups(ctx, &eks.ListNodegroupsInput{ClusterName: aws.String("c1")})
	require.NoError(t, err)
	require.Equal(t, []string{"gpu"}, list.Nodegroups)

	del, err := f.EKS.DeleteNodegroup(ctx, &eks.DeleteNodegroupInput{ClusterName: aws.String("c1"), NodegroupName: aws.String("gpu")})
	require.NoError(t, err)
	require.Equal(t, ekstypes.NodegroupStatusDeleting, del.Nodegroup.Status)
	require.NoError(t, eks.NewNodegroupDeletedWaiter(f.EKS, func(o *eks.NodegroupDeletedWaiterOptions) {
		o.MinDelay, o.MaxDelay = waiterDelay, waiterDelay
	}).Wait(ctx, in, time.Second))

	_, err = f.EKS.DescribeNodegroup(ctx, in)
	var notFound *ekstypes.ResourceNotFoundException
	require.ErrorAs(t, err, &notFound)
	require.EqualError(t, err, "ResourceNotFoundException: No node group found for name: gpu.")
	require.Equal(t, 0, f.Store.ResourceCounts()["nodegroups"])
}

// TestFakeEKSTransitions pins SeedEKSTransitions: later clusters and node
// groups report CREATING (DELETING) for exactly that many describes.
// Mutation: ignore the seeded counts and always use 1 -> the 0 and 3/2 rows RED.
func TestFakeEKSTransitions(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		createPolls, deletePolls int
	}{
		{"immediate", 0, 0},
		{"three creating, two deleting", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := New()
			f.Store.SeedEKSTransitions(tc.createPolls, tc.deletePolls)

			_, err := f.EKS.CreateCluster(ctx, &eks.CreateClusterInput{Name: aws.String("c1"), RoleArn: aws.String(testRoleARN)})
			require.NoError(t, err)
			cin := &eks.DescribeClusterInput{Name: aws.String("c1")}
			for i := range tc.createPolls {
				out, err := f.EKS.DescribeCluster(ctx, cin)
				require.NoError(t, err)
				require.Equal(t, ekstypes.ClusterStatusCreating, out.Cluster.Status, "describe %d", i+1)
			}
			out, err := f.EKS.DescribeCluster(ctx, cin)
			require.NoError(t, err)
			require.Equal(t, ekstypes.ClusterStatusActive, out.Cluster.Status)

			_, err = f.EKS.CreateNodegroup(ctx, &eks.CreateNodegroupInput{
				ClusterName: aws.String("c1"), NodegroupName: aws.String("ng"), NodeRole: aws.String(testRoleARN),
			})
			require.NoError(t, err)
			nin := &eks.DescribeNodegroupInput{ClusterName: aws.String("c1"), NodegroupName: aws.String("ng")}
			for i := range tc.createPolls {
				ng, err := f.EKS.DescribeNodegroup(ctx, nin)
				require.NoError(t, err)
				require.Equal(t, ekstypes.NodegroupStatusCreating, ng.Nodegroup.Status, "describe %d", i+1)
			}
			ng, err := f.EKS.DescribeNodegroup(ctx, nin)
			require.NoError(t, err)
			require.Equal(t, ekstypes.NodegroupStatusActive, ng.Nodegroup.Status)

			_, err = f.EKS.DeleteNodegroup(ctx, &eks.DeleteNodegroupInput{ClusterName: aws.String("c1"), NodegroupName: aws.String("ng")})
			require.NoError(t, err)
			for i := range tc.deletePolls {
				ng, err := f.EKS.DescribeNodegroup(ctx, nin)
				require.NoError(t, err)
				require.Equal(t, ekstypes.NodegroupStatusDeleting, ng.Nodegroup.Status, "describe %d", i+1)
			}
			_, err = f.EKS.DescribeNodegroup(ctx, nin)
			var notFound *ekstypes.ResourceNotFoundException
			require.ErrorAs(t, err, &notFound)

			_, err = f.EKS.DeleteCluster(ctx, &eks.DeleteClusterInput{Name: aws.String("c1")})
			require.NoError(t, err)
			for i := range tc.deletePolls {
				out, err := f.EKS.DescribeCluster(ctx, cin)
				require.NoError(t, err)
				require.Equal(t, ekstypes.ClusterStatusDeleting, out.Cluster.Status, "describe %d", i+1)
			}
			_, err = f.EKS.DescribeCluster(ctx, cin)
			require.ErrorAs(t, err, &notFound)
			require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
		})
	}
}

// TestFakeEKSSeedNextClusterEndpoint pins that the seeded endpoint is
// one-shot: the next cluster gets it, the one after gets the default.
// Mutation: keep the seed after use -> the second cluster's row RED.
func TestFakeEKSSeedNextClusterEndpoint(t *testing.T) {
	f := New()
	f.Store.SeedNextClusterEndpoint("https://127.0.0.1:6443", "Y2E=")
	createActiveCluster(t, f, "first")
	createActiveCluster(t, f, "second")

	for _, tc := range []struct{ cluster, endpoint, ca string }{
		{"first", "https://127.0.0.1:6443", "Y2E="},
		{"second", "https://second.fake-eks.local", base64.StdEncoding.EncodeToString([]byte("fake-ca"))},
	} {
		t.Run(tc.cluster, func(t *testing.T) {
			out, err := f.EKS.DescribeCluster(t.Context(), &eks.DescribeClusterInput{Name: aws.String(tc.cluster)})
			require.NoError(t, err)
			require.Equal(t, tc.endpoint, aws.ToString(out.Cluster.Endpoint))
			require.Equal(t, tc.ca, aws.ToString(out.Cluster.CertificateAuthority.Data))
		})
	}
}

// TestFakeEKSDependencies pins the API's ordering rules.
// Mutation: drop the node-group check in DeleteCluster -> the first row RED.
func TestFakeEKSDependencies(t *testing.T) {
	isInUse := func(err error) bool { var e *ekstypes.ResourceInUseException; return errors.As(err, &e) }
	isInvalid := func(err error) bool { var e *ekstypes.InvalidRequestException; return errors.As(err, &e) }
	isNotFound := func(err error) bool { var e *ekstypes.ResourceNotFoundException; return errors.As(err, &e) }

	for _, tc := range []struct {
		name    string
		call    func(t *testing.T, f *Fake) error
		wantErr string
		isType  func(error) bool
	}{
		{"delete a cluster that has a node group", func(t *testing.T, f *Fake) error {
			f.SeedEKSEnvironment("us-west-2", "c1")
			_, err := f.EKS.DeleteCluster(t.Context(), &eks.DeleteClusterInput{Name: aws.String("c1")})
			out, derr := f.EKS.DescribeCluster(t.Context(), &eks.DescribeClusterInput{Name: aws.String("c1")})
			require.NoError(t, derr)
			require.Equal(t, ekstypes.ClusterStatusActive, out.Cluster.Status, "the cluster is kept")
			return err
		}, "ResourceInUseException: Cluster has nodegroups attached", isInUse},
		{"create a node group on a CREATING cluster", func(t *testing.T, f *Fake) error {
			_, err := f.EKS.CreateCluster(t.Context(), &eks.CreateClusterInput{Name: aws.String("c1"), RoleArn: aws.String(testRoleARN)})
			require.NoError(t, err)
			_, err = f.EKS.CreateNodegroup(t.Context(), &eks.CreateNodegroupInput{
				ClusterName: aws.String("c1"), NodegroupName: aws.String("ng"), NodeRole: aws.String(testRoleARN),
			})
			require.Equal(t, 0, f.Store.ResourceCounts()["nodegroups"])
			return err
		}, "InvalidRequestException: Cluster c1 is CREATING, not ACTIVE", isInvalid},
		{"create an existing cluster", func(t *testing.T, f *Fake) error {
			createActiveCluster(t, f, "c1")
			_, err := f.EKS.CreateCluster(t.Context(), &eks.CreateClusterInput{Name: aws.String("c1"), RoleArn: aws.String(testRoleARN)})
			return err
		}, "ResourceInUseException: Cluster already exists with name: c1", isInUse},
		{"create an existing node group", func(t *testing.T, f *Fake) error {
			f.SeedEKSEnvironment("us-west-2", "c1")
			_, err := f.EKS.CreateNodegroup(t.Context(), &eks.CreateNodegroupInput{
				ClusterName: aws.String("c1"), NodegroupName: aws.String("ng"), NodeRole: aws.String(testRoleARN),
			})
			return err
		}, "ResourceInUseException: NodeGroup already exists with name ng and cluster name c1", isInUse},
		{"create a node group on a missing cluster", func(t *testing.T, f *Fake) error {
			_, err := f.EKS.CreateNodegroup(t.Context(), &eks.CreateNodegroupInput{
				ClusterName: aws.String("nope"), NodegroupName: aws.String("ng"), NodeRole: aws.String(testRoleARN),
			})
			return err
		}, "ResourceNotFoundException: No cluster found for name: nope.", isNotFound},
		{"delete a missing cluster", func(t *testing.T, f *Fake) error {
			_, err := f.EKS.DeleteCluster(t.Context(), &eks.DeleteClusterInput{Name: aws.String("nope")})
			return err
		}, "ResourceNotFoundException: No cluster found for name: nope.", isNotFound},
		{"delete a missing node group", func(t *testing.T, f *Fake) error {
			createActiveCluster(t, f, "c1")
			_, err := f.EKS.DeleteNodegroup(t.Context(), &eks.DeleteNodegroupInput{ClusterName: aws.String("c1"), NodegroupName: aws.String("nope")})
			return err
		}, "ResourceNotFoundException: No node group found for name: nope.", isNotFound},
		{"list the node groups of a missing cluster", func(t *testing.T, f *Fake) error {
			_, err := f.EKS.ListNodegroups(t.Context(), &eks.ListNodegroupsInput{ClusterName: aws.String("nope")})
			return err
		}, "ResourceNotFoundException: No cluster found for name: nope.", isNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(t, New())
			require.EqualError(t, err, tc.wantErr)
			require.True(t, tc.isType(err), "%T is not the SDK's typed exception", err)
		})
	}
}

// TestFakeIAMRoleLifecycle pins the role calls the provider and the sweep use.
// Mutation: return Tags from ListRoles -> RED.
func TestFakeIAMRoleLifecycle(t *testing.T) {
	ctx := t.Context()
	f := New()
	created := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	f.Store.SetClock(func() time.Time { return created })
	tags := []iamtypes.Tag{
		{Key: aws.String("Project"), Value: aws.String("holodeck")},
		{Key: aws.String("holodeck.nvidia.com/cluster"), Value: aws.String("c1")},
	}
	policies := []string{
		"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
		"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
	}

	out, err := f.IAM.CreateRole(ctx, &iam.CreateRoleInput{
		RoleName:                 aws.String("c1-eks-node"),
		Path:                     aws.String("/holodeck/"),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17"}`),
		Tags:                     tags,
	})
	require.NoError(t, err)
	require.Equal(t, "arn:aws:iam::123456789012:role/holodeck/c1-eks-node", aws.ToString(out.Role.Arn))
	require.Equal(t, created, aws.ToTime(out.Role.CreateDate))

	_, err = f.IAM.CreateRole(ctx, &iam.CreateRoleInput{RoleName: aws.String("c1-eks-node"), Path: aws.String("/holodeck/")})
	require.EqualError(t, err, "EntityAlreadyExists: Role with name c1-eks-node already exists.")
	var exists *iamtypes.EntityAlreadyExistsException
	require.ErrorAs(t, err, &exists)

	got, err := f.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String("c1-eks-node")})
	require.NoError(t, err)
	require.Equal(t, tags, got.Role.Tags)
	require.Equal(t, "/holodeck/", aws.ToString(got.Role.Path))

	listed, err := f.IAM.ListRoles(ctx, &iam.ListRolesInput{PathPrefix: aws.String("/holodeck/")})
	require.NoError(t, err)
	require.Len(t, listed.Roles, 1)
	require.Equal(t, "c1-eks-node", aws.ToString(listed.Roles[0].RoleName))
	require.Equal(t, created, aws.ToTime(listed.Roles[0].CreateDate))
	require.Nil(t, listed.Roles[0].Tags, "ListRoles omits tags, like the real API")
	require.False(t, listed.IsTruncated)

	other, err := f.IAM.ListRoles(ctx, &iam.ListRolesInput{PathPrefix: aws.String("/other/")})
	require.NoError(t, err)
	require.Empty(t, other.Roles)

	for _, arn := range policies {
		_, err = f.IAM.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: aws.String("c1-eks-node"), PolicyArn: aws.String(arn)})
		require.NoError(t, err)
	}
	attached, err := f.IAM.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String("c1-eks-node")})
	require.NoError(t, err)
	require.Equal(t, []iamtypes.AttachedPolicy{
		{PolicyArn: aws.String(policies[0]), PolicyName: aws.String("AmazonEKSWorkerNodePolicy")},
		{PolicyArn: aws.String(policies[1]), PolicyName: aws.String("AmazonEKS_CNI_Policy")},
	}, attached.AttachedPolicies)

	_, err = f.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String("c1-eks-node")})
	require.EqualError(t, err, "DeleteConflict: Cannot delete entity, must detach all policies first.")
	var conflict *iamtypes.DeleteConflictException
	require.ErrorAs(t, err, &conflict)
	_, err = f.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String("c1-eks-node")})
	require.NoError(t, err, "the role is kept")

	_, err = f.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{
		RoleName: aws.String("c1-eks-node"), PolicyArn: aws.String("arn:aws:iam::aws:policy/NotAttached"),
	})
	require.EqualError(t, err, "NoSuchEntity: Policy arn:aws:iam::aws:policy/NotAttached was not found.")

	for _, arn := range policies {
		_, err = f.IAM.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: aws.String("c1-eks-node"), PolicyArn: aws.String(arn)})
		require.NoError(t, err)
	}
	_, err = f.IAM.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String("c1-eks-node")})
	require.NoError(t, err)

	_, err = f.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String("c1-eks-node")})
	require.EqualError(t, err, "NoSuchEntity: The role with name c1-eks-node cannot be found.")
	var noSuch *iamtypes.NoSuchEntityException
	require.ErrorAs(t, err, &noSuch)
	require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
}

// TestFakeIAMDefaultClock pins that without SetClock a role's CreateDate is
// the wall clock. Mutation: leave CreateDate unset by default -> RED.
func TestFakeIAMDefaultClock(t *testing.T) {
	f := New()
	before := time.Now()
	out, err := f.IAM.CreateRole(t.Context(), &iam.CreateRoleInput{RoleName: aws.String("r")})
	require.NoError(t, err)
	after := time.Now()
	require.Equal(t, "arn:aws:iam::123456789012:role/r", aws.ToString(out.Role.Arn), "the default path is /")
	require.WithinRange(t, aws.ToTime(out.Role.CreateDate), before, after)
}

// TestFakeServiceQuotas pins the seeded quotas the preflight reads.
// Mutation: return 0 for unseeded codes -> the L-NOPE row RED.
func TestFakeServiceQuotas(t *testing.T) {
	for _, tc := range []struct {
		name, service, code string
		seed                *float64
		want                float64
		wantErr             string
	}{
		{name: "vpcs per region", service: "vpc", code: "L-F678F1CE", want: 5},
		{name: "on-demand standard vCPUs", service: "ec2", code: "L-DB2E81BA", want: 64},
		{name: "on-demand G and VT vCPUs", service: "ec2", code: "L-417A185B", want: 96},
		{name: "seeded to zero", service: "ec2", code: "L-DB2E81BA", seed: aws.Float64(0), want: 0},
		{name: "unknown code", service: "ec2", code: "L-NOPE",
			wantErr: "NoSuchResourceException: The service quota ec2/L-NOPE does not exist."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := New()
			if tc.seed != nil {
				f.Store.SeedServiceQuota(tc.service, tc.code, *tc.seed)
			}
			out, err := f.ServiceQuotas.GetServiceQuota(t.Context(), &servicequotas.GetServiceQuotaInput{
				ServiceCode: aws.String(tc.service), QuotaCode: aws.String(tc.code),
			})
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				var noSuch *sqtypes.NoSuchResourceException
				require.ErrorAs(t, err, &noSuch)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, aws.ToFloat64(out.Quota.Value))
			require.Equal(t, tc.service, aws.ToString(out.Quota.ServiceCode))
			require.Equal(t, tc.code, aws.ToString(out.Quota.QuotaCode))
		})
	}
}

// TestFakeClassicELB pins the Classic ELB fake and its call keys, which must
// not collide with ELBv2's DescribeLoadBalancers and DeleteLoadBalancer.
// Mutation: record under the ELBv2 key -> RED. Mutation: fail the delete of
// an unknown name -> RED.
func TestFakeClassicELB(t *testing.T) {
	ctx := t.Context()
	f := New()
	f.Store.SeedClassicLoadBalancer("vpc-a", "a1")
	f.Store.SeedClassicLoadBalancer("vpc-b", "b1")

	all, err := f.ELB.DescribeLoadBalancers(ctx, &elasticloadbalancing.DescribeLoadBalancersInput{})
	require.NoError(t, err)
	require.Len(t, all.LoadBalancerDescriptions, 2)
	require.Equal(t, "a1", aws.ToString(all.LoadBalancerDescriptions[0].LoadBalancerName))
	require.Equal(t, "vpc-a", aws.ToString(all.LoadBalancerDescriptions[0].VPCId))
	require.Equal(t, "b1", aws.ToString(all.LoadBalancerDescriptions[1].LoadBalancerName))
	require.Equal(t, "vpc-b", aws.ToString(all.LoadBalancerDescriptions[1].VPCId))

	_, err = f.ELB.DescribeLoadBalancers(ctx, &elasticloadbalancing.DescribeLoadBalancersInput{LoadBalancerNames: []string{"zz"}})
	require.EqualError(t, err, "LoadBalancerNotFound: There is no ACTIVE Load Balancer named 'zz'")
	var notFound *elbtypes.AccessPointNotFoundException
	require.ErrorAs(t, err, &notFound)

	_, err = f.ELB.DeleteLoadBalancer(ctx, &elasticloadbalancing.DeleteLoadBalancerInput{LoadBalancerName: aws.String("a1")})
	require.NoError(t, err)
	require.Equal(t, 1, f.Store.ResourceCounts()["classicloadbalancers"])
	left, err := f.ELB.DescribeLoadBalancers(ctx, &elasticloadbalancing.DescribeLoadBalancersInput{LoadBalancerNames: []string{"b1"}})
	require.NoError(t, err)
	require.Len(t, left.LoadBalancerDescriptions, 1)

	// The Classic ELB API reference (2012-06-01) for DeleteLoadBalancer: "If
	// the load balancer does not exist or has already been deleted, the call
	// to DeleteLoadBalancer still succeeds."
	_, err = f.ELB.DeleteLoadBalancer(ctx, &elasticloadbalancing.DeleteLoadBalancerInput{LoadBalancerName: aws.String("zz")})
	require.NoError(t, err)
	require.Equal(t, 1, f.Store.ResourceCounts()["classicloadbalancers"])

	require.Equal(t, 2, f.Store.CallsTo("DeleteClassicLoadBalancer"))
	require.Equal(t, 3, f.Store.CallsTo("DescribeClassicLoadBalancers"))
	require.Equal(t, 0, f.Store.CallsTo("DeleteLoadBalancer"))
	require.Equal(t, 0, f.Store.CallsTo("DescribeLoadBalancers"))

	f.Store.FailNext("DeleteClassicLoadBalancer", errors.New("injected"))
	_, err = f.ELB.DeleteLoadBalancer(ctx, &elasticloadbalancing.DeleteLoadBalancerInput{LoadBalancerName: aws.String("b1")})
	require.EqualError(t, err, "injected")
	require.Equal(t, 1, f.Store.ResourceCounts()["classicloadbalancers"])
}

// TestFakeEC2StrictRouteTables pins the opt-in dependency check.
// Mutation: drop the strict check -> the first row RED. Mutation: DeleteSubnet
// keeps its route-table associations -> the deleted-subnet row RED.
func TestFakeEC2StrictRouteTables(t *testing.T) {
	// setup returns a route table associated with a new subnet, and the
	// association and subnet IDs.
	setup := func(t *testing.T, f *Fake) (rtID, assocID, subnetID string) {
		t.Helper()
		ctx := t.Context()
		vpc, err := f.EC2.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
		require.NoError(t, err)
		sn, err := f.EC2.CreateSubnet(ctx, &ec2.CreateSubnetInput{VpcId: vpc.Vpc.VpcId, CidrBlock: aws.String("10.0.0.0/19")})
		require.NoError(t, err)
		rt, err := f.EC2.CreateRouteTable(ctx, &ec2.CreateRouteTableInput{VpcId: vpc.Vpc.VpcId})
		require.NoError(t, err)
		assoc, err := f.EC2.AssociateRouteTable(ctx, &ec2.AssociateRouteTableInput{RouteTableId: rt.RouteTable.RouteTableId, SubnetId: sn.Subnet.SubnetId})
		require.NoError(t, err)
		return aws.ToString(rt.RouteTable.RouteTableId), aws.ToString(assoc.AssociationId), aws.ToString(sn.Subnet.SubnetId)
	}

	for _, tc := range []struct {
		name    string
		strict  bool
		before  func(t *testing.T, f *Fake, assocID, subnetID string)
		wantErr string // %s is the route table ID
	}{
		{name: "strict, still associated", strict: true, wantErr: "DependencyViolation: route table %s has associations"},
		{name: "strict, disassociated first", strict: true, before: func(t *testing.T, f *Fake, assocID, _ string) {
			_, err := f.EC2.DisassociateRouteTable(t.Context(), &ec2.DisassociateRouteTableInput{AssociationId: aws.String(assocID)})
			require.NoError(t, err)
		}},
		{name: "strict, subnet deleted first", strict: true, before: func(t *testing.T, f *Fake, _, subnetID string) {
			_, err := f.EC2.DeleteSubnet(t.Context(), &ec2.DeleteSubnetInput{SubnetId: aws.String(subnetID)})
			require.NoError(t, err)
		}},
		{name: "not strict, still associated (the old behaviour)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := New()
			if tc.strict {
				f.Store.StrictDependencies()
			}
			rtID, assocID, subnetID := setup(t, f)
			if tc.before != nil {
				tc.before(t, f, assocID, subnetID)
			}
			_, err := f.EC2.DeleteRouteTable(t.Context(), &ec2.DeleteRouteTableInput{RouteTableId: aws.String(rtID)})
			if tc.wantErr != "" {
				require.EqualError(t, err, fmt.Sprintf(tc.wantErr, rtID))
				require.Equal(t, 1, f.Store.ResourceCounts()["routetables"], "the route table is kept")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 0, f.Store.ResourceCounts()["routetables"])
		})
	}
}

// TestFakeEC2StrictSecurityGroups pins the opt-in dependency checks of
// security groups and their VPC: a rule that names another group keeps that
// group, and a group other than the default one keeps the VPC.
// TestFakeEC2StrictSecurityGroupInUse pins the check for instances.
// Mutations: drop the ingress or the egress check -> its row deletes the
// group -> RED; count a group's own rules -> the "own rule" row is RED; drop
// the VPC check, or count the default group -> the VPC deletes are RED.
func TestFakeEC2StrictSecurityGroups(t *testing.T) {
	naming := func(id string) []ec2types.IpPermission {
		return []ec2types.IpPermission{{IpProtocol: aws.String("-1"), UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(id)}}}}
	}
	for _, tc := range []struct {
		name   string
		strict bool
		rules  func(target, other *ec2types.SecurityGroup)
		kept   bool
	}{
		{name: "named by an ingress rule", strict: true, kept: true, rules: func(target, other *ec2types.SecurityGroup) {
			other.IpPermissions = naming(aws.ToString(target.GroupId))
		}},
		{name: "named by an egress rule", strict: true, kept: true, rules: func(target, other *ec2types.SecurityGroup) {
			other.IpPermissionsEgress = naming(aws.ToString(target.GroupId))
		}},
		{name: "own rule", strict: true, rules: func(target, _ *ec2types.SecurityGroup) {
			target.IpPermissions = naming(aws.ToString(target.GroupId))
		}},
		{name: "not strict (the old behaviour)", rules: func(target, other *ec2types.SecurityGroup) {
			other.IpPermissions = naming(aws.ToString(target.GroupId))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := New()
			if tc.strict {
				f.Store.StrictSecurityGroups()
			}
			vpc, err := f.EC2.CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
			require.NoError(t, err)
			ids := map[string]string{}
			for _, name := range []string{"default", "target", "other"} {
				sg, err := f.EC2.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{GroupName: aws.String(name), VpcId: vpc.Vpc.VpcId})
				require.NoError(t, err)
				ids[name] = aws.ToString(sg.GroupId)
			}
			tc.rules(f.Store.SecurityGroups[ids["target"]], f.Store.SecurityGroups[ids["other"]])
			vpcInUse := "DependencyViolation: The vpc '" + aws.ToString(vpc.Vpc.VpcId) + "' has dependencies and cannot be deleted"
			if tc.strict {
				_, err = f.EC2.DeleteVpc(t.Context(), &ec2.DeleteVpcInput{VpcId: vpc.Vpc.VpcId})
				require.EqualError(t, err, vpcInUse)
			}

			_, err = f.EC2.DeleteSecurityGroup(t.Context(), &ec2.DeleteSecurityGroupInput{GroupId: aws.String(ids["target"])})
			if tc.kept {
				require.EqualError(t, err, "DependencyViolation: resource "+ids["target"]+" has a dependent object")
				require.Contains(t, f.Store.SecurityGroups, ids["target"])
				return
			}
			require.NoError(t, err)
			require.NotContains(t, f.Store.SecurityGroups, ids["target"])
			_, err = f.EC2.DeleteSecurityGroup(t.Context(), &ec2.DeleteSecurityGroupInput{GroupId: aws.String(ids["other"])})
			require.NoError(t, err)
			_, err = f.EC2.DeleteVpc(t.Context(), &ec2.DeleteVpcInput{VpcId: vpc.Vpc.VpcId})
			require.NoError(t, err)
			require.Contains(t, f.Store.SecurityGroups, ids["default"])
		})
	}
}

// TestFakeEC2StrictSecurityGroupInUse pins that a security group an instance
// uses cannot be deleted until the instance is terminated, whether
// RunInstances names the group on the network interface or on the instance,
// and that another group can.
// Mutations: drop the check, or record no groups on the network interface
// -> the first delete succeeds -> RED; count every network interface -> the
// unused group stays -> RED.
func TestFakeEC2StrictSecurityGroupInUse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input func(sg string) *ec2.RunInstancesInput
	}{
		{name: "group of the network interface", input: func(sg string) *ec2.RunInstancesInput {
			return &ec2.RunInstancesInput{NetworkInterfaces: []ec2types.InstanceNetworkInterfaceSpecification{{Groups: []string{sg}}}}
		}},
		{name: "group of the instance", input: func(sg string) *ec2.RunInstancesInput {
			return &ec2.RunInstancesInput{SecurityGroupIds: []string{sg}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := New()
			f.Store.StrictSecurityGroups()
			group := func(name string) string {
				sg, err := f.EC2.CreateSecurityGroup(t.Context(), &ec2.CreateSecurityGroupInput{GroupName: aws.String(name)})
				require.NoError(t, err)
				return aws.ToString(sg.GroupId)
			}
			used, unused := group("used"), group("unused")
			run, err := f.EC2.RunInstances(t.Context(), tc.input(used))
			require.NoError(t, err)

			_, err = f.EC2.DeleteSecurityGroup(t.Context(), &ec2.DeleteSecurityGroupInput{GroupId: aws.String(used)})
			require.EqualError(t, err, "DependencyViolation: resource "+used+" has a dependent object")
			_, err = f.EC2.DeleteSecurityGroup(t.Context(), &ec2.DeleteSecurityGroupInput{GroupId: aws.String(unused)})
			require.NoError(t, err)

			_, err = f.EC2.TerminateInstances(t.Context(), &ec2.TerminateInstancesInput{
				InstanceIds: []string{aws.ToString(run.Instances[0].InstanceId)},
			})
			require.NoError(t, err)
			_, err = f.EC2.DeleteSecurityGroup(t.Context(), &ec2.DeleteSecurityGroupInput{GroupId: aws.String(used)})
			require.NoError(t, err)
			require.Empty(t, f.Store.SecurityGroups)
		})
	}
}

// TestFakeEC2RevokeRemovesNamedRules pins that a revoke removes, in its own
// direction, only the sources or destinations its request names, and leaves
// the output of an earlier describe as it was.
// Mutations: remove every rule whatever the request names -> each row is
// RED; ignore the protocol or a port -> the "other" rows are RED; filter the
// slices in place -> the earlier describe changes -> RED.
func TestFakeEC2RevokeRemovesNamedRules(t *testing.T) {
	pairs := func(ids ...string) []ec2types.UserIdGroupPair {
		var out []ec2types.UserIdGroupPair
		for _, id := range ids {
			out = append(out, ec2types.UserIdGroupPair{GroupId: aws.String(id)})
		}
		return out
	}
	perm := func(protocol string, from, to int32) ec2types.IpPermission {
		return ec2types.IpPermission{IpProtocol: aws.String(protocol), FromPort: aws.Int32(from), ToPort: aws.Int32(to)}
	}
	// rules returns a rule with each kind of source, less what drop clears,
	// and a rule with one source.
	rules := func(drop func(p *ec2types.IpPermission)) []ec2types.IpPermission {
		p := perm("tcp", 22, 23)
		p.IpRanges = []ec2types.IpRange{{CidrIp: aws.String("10.0.0.0/16")}}
		p.Ipv6Ranges = []ec2types.Ipv6Range{{CidrIpv6: aws.String("2001:db8::/32")}}
		p.PrefixListIds = []ec2types.PrefixListId{{PrefixListId: aws.String("pl-1")}}
		p.UserIdGroupPairs = pairs("sg-a", "sg-b")
		drop(&p)
		last := perm("udp", 53, 53)
		last.UserIdGroupPairs = pairs("sg-a")
		return []ec2types.IpPermission{p, last}
	}
	all := func(*ec2types.IpPermission) {}
	named := func(p ec2types.IpPermission, edit func(p *ec2types.IpPermission)) []ec2types.IpPermission {
		edit(&p)
		return []ec2types.IpPermission{p}
	}
	groupA := func(p *ec2types.IpPermission) { p.UserIdGroupPairs = pairs("sg-a") }
	for _, tc := range []struct {
		name    string
		revoked []ec2types.IpPermission
		want    []ec2types.IpPermission
	}{
		{name: "nothing", want: rules(all)},
		{name: "no source", revoked: named(perm("tcp", 22, 23), all), want: rules(all)},
		{name: "one group", revoked: named(perm("tcp", 22, 23), groupA),
			want: rules(func(p *ec2types.IpPermission) { p.UserIdGroupPairs = pairs("sg-b") })},
		{name: "address range", revoked: named(perm("tcp", 22, 23), func(p *ec2types.IpPermission) {
			p.IpRanges = []ec2types.IpRange{{CidrIp: aws.String("10.0.0.0/16")}}
		}), want: rules(func(p *ec2types.IpPermission) { p.IpRanges = nil })},
		{name: "IPv6 range", revoked: named(perm("tcp", 22, 23), func(p *ec2types.IpPermission) {
			p.Ipv6Ranges = []ec2types.Ipv6Range{{CidrIpv6: aws.String("2001:db8::/32")}}
		}), want: rules(func(p *ec2types.IpPermission) { p.Ipv6Ranges = nil })},
		{name: "prefix list", revoked: named(perm("tcp", 22, 23), func(p *ec2types.IpPermission) {
			p.PrefixListIds = []ec2types.PrefixListId{{PrefixListId: aws.String("pl-1")}}
		}), want: rules(func(p *ec2types.IpPermission) { p.PrefixListIds = nil })},
		{name: "last source", revoked: named(perm("udp", 53, 53), groupA), want: rules(all)[:1]},
		{name: "other protocol", revoked: named(perm("udp", 22, 23), groupA), want: rules(all)},
		{name: "other first port", revoked: named(perm("tcp", 21, 23), groupA), want: rules(all)},
		{name: "other last port", revoked: named(perm("tcp", 22, 24), groupA), want: rules(all)},
	} {
		for _, direction := range []string{"ingress", "egress"} {
			t.Run(tc.name+", "+direction, func(t *testing.T) {
				f := New()
				f.Store.SecurityGroups["sg-1"] = &ec2types.SecurityGroup{
					GroupId: aws.String("sg-1"), IpPermissions: rules(all), IpPermissionsEgress: rules(all),
				}
				before, err := f.EC2.DescribeSecurityGroups(t.Context(), &ec2.DescribeSecurityGroupsInput{GroupIds: []string{"sg-1"}})
				require.NoError(t, err)
				wantIngress, wantEgress := tc.want, rules(all)
				if direction == "ingress" {
					_, err = f.EC2.RevokeSecurityGroupIngress(t.Context(), &ec2.RevokeSecurityGroupIngressInput{
						GroupId: aws.String("sg-1"), IpPermissions: tc.revoked,
					})
				} else {
					wantIngress, wantEgress = rules(all), tc.want
					_, err = f.EC2.RevokeSecurityGroupEgress(t.Context(), &ec2.RevokeSecurityGroupEgressInput{
						GroupId: aws.String("sg-1"), IpPermissions: tc.revoked,
					})
				}
				require.NoError(t, err)

				sg := f.Store.SecurityGroups["sg-1"]
				require.Equal(t, wantIngress, sg.IpPermissions)
				require.Equal(t, wantEgress, sg.IpPermissionsEgress)
				require.Equal(t, rules(all), before.SecurityGroups[0].IpPermissions)
				require.Equal(t, rules(all), before.SecurityGroups[0].IpPermissionsEgress)
			})
		}
	}
}

// TestFakeEC2NewMethodsNotFound pins the not-found codes of the new EC2
// methods, in the existing fake's shape.
func TestFakeEC2NewMethodsNotFound(t *testing.T) {
	f := New()
	for _, tc := range []struct {
		name    string
		call    func() error
		wantErr string
	}{
		{"DisassociateRouteTable", func() error {
			_, err := f.EC2.DisassociateRouteTable(t.Context(), &ec2.DisassociateRouteTableInput{AssociationId: aws.String("rtbassoc-x")})
			return err
		}, "InvalidAssociationID.NotFound: resource rtbassoc-x not found"},
		{"DescribeVolumes", func() error {
			_, err := f.EC2.DescribeVolumes(t.Context(), &ec2.DescribeVolumesInput{VolumeIds: []string{"vol-x"}})
			return err
		}, "InvalidVolume.NotFound: resource vol-x not found"},
		{"DeleteVolume", func() error {
			_, err := f.EC2.DeleteVolume(t.Context(), &ec2.DeleteVolumeInput{VolumeId: aws.String("vol-x")})
			return err
		}, "InvalidVolume.NotFound: resource vol-x not found"},
		{"DeleteNetworkInterface", func() error {
			_, err := f.EC2.DeleteNetworkInterface(t.Context(), &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String("eni-x")})
			return err
		}, "InvalidNetworkInterfaceID.NotFound: resource eni-x not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.EqualError(t, tc.call(), tc.wantErr)
		})
	}
}

// TestFakeEC2Filters pins the filters the EKS teardown scopes its deletes by.
// Mutation: ignore the vpc-id filter -> RED. Mutation: ignore the
// attachment.vpc-id filter -> RED. Mutation: ignore the status filter -> RED.
func TestFakeEC2Filters(t *testing.T) {
	ctx := t.Context()
	f := New()
	ids := map[string]map[string]string{}
	for _, name := range []string{"A", "B"} {
		vpc, err := f.EC2.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
		require.NoError(t, err)
		rt, err := f.EC2.CreateRouteTable(ctx, &ec2.CreateRouteTableInput{VpcId: vpc.Vpc.VpcId})
		require.NoError(t, err)
		igw, err := f.EC2.CreateInternetGateway(ctx, &ec2.CreateInternetGatewayInput{})
		require.NoError(t, err)
		_, err = f.EC2.AttachInternetGateway(ctx, &ec2.AttachInternetGatewayInput{InternetGatewayId: igw.InternetGateway.InternetGatewayId, VpcId: vpc.Vpc.VpcId})
		require.NoError(t, err)
		ids[name] = map[string]string{
			"vpc": aws.ToString(vpc.Vpc.VpcId), "rtb": aws.ToString(rt.RouteTable.RouteTableId), "igw": aws.ToString(igw.InternetGateway.InternetGatewayId),
		}
	}

	rts, err := f.EC2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{
		Filters: []ec2types.Filter{{Name: aws.String("vpc-id"), Values: []string{ids["A"]["vpc"]}}},
	})
	require.NoError(t, err)
	require.Len(t, rts.RouteTables, 1)
	require.Equal(t, ids["A"]["rtb"], aws.ToString(rts.RouteTables[0].RouteTableId))

	igws, err := f.EC2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{
		Filters: []ec2types.Filter{{Name: aws.String("attachment.vpc-id"), Values: []string{ids["A"]["vpc"]}}},
	})
	require.NoError(t, err)
	require.Len(t, igws.InternetGateways, 1)
	require.Equal(t, ids["A"]["igw"], aws.ToString(igws.InternetGateways[0].InternetGatewayId))

	allRTs, err := f.EC2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{})
	require.NoError(t, err)
	require.Len(t, allRTs.RouteTables, 2, "no filter lists every route table")

	owned := ec2types.Tag{Key: aws.String("kubernetes.io/cluster/c"), Value: aws.String("owned")}
	match := f.Store.SeedVolume(ec2types.Volume{State: ec2types.VolumeStateAvailable, Tags: []ec2types.Tag{owned}})
	f.Store.SeedVolume(ec2types.Volume{State: ec2types.VolumeStateInUse, Tags: []ec2types.Tag{owned}})
	f.Store.SeedVolume(ec2types.Volume{State: ec2types.VolumeStateAvailable, Tags: []ec2types.Tag{
		{Key: aws.String("kubernetes.io/cluster/other"), Value: aws.String("owned")},
	}})
	f.Store.SeedVolume(ec2types.Volume{State: ec2types.VolumeStateAvailable})

	vols, err := f.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:kubernetes.io/cluster/c"), Values: []string{"owned"}},
		{Name: aws.String("status"), Values: []string{"available"}},
	}})
	require.NoError(t, err)
	require.Len(t, vols.Volumes, 1)
	require.Equal(t, match, aws.ToString(vols.Volumes[0].VolumeId))

	_, err = f.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{Filters: []ec2types.Filter{
		{Name: aws.String("attachment.instance-id"), Values: []string{"i-x"}},
	}})
	require.EqualError(t, err, `awsfake: DescribeVolumes filter "attachment.instance-id" is not modelled`)
}

// TestFakeEC2VolumesAndNetworkInterfaces pins the seed and delete paths the
// teardown's volume and ENI steps use.
// Mutation: DeleteNetworkInterface leaves the interface in the store -> RED.
func TestFakeEC2VolumesAndNetworkInterfaces(t *testing.T) {
	ctx := t.Context()
	f := New()
	vol := f.Store.SeedVolume(ec2types.Volume{State: ec2types.VolumeStateAvailable})
	eni := f.Store.SeedNetworkInterface("vpc-a", ec2types.NetworkInterfaceStatusAvailable)
	require.Equal(t, 1, f.Store.ResourceCounts()["volumes"])
	require.Equal(t, 1, f.Store.ResourceCounts()["networkinterfaces"])

	byID, err := f.EC2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{VolumeIds: []string{vol}})
	require.NoError(t, err)
	require.Len(t, byID.Volumes, 1)
	require.Equal(t, ec2types.VolumeStateAvailable, byID.Volumes[0].State)

	enis, err := f.EC2.DescribeNetworkInterfaces(ctx, &ec2.DescribeNetworkInterfacesInput{
		Filters: []ec2types.Filter{{Name: aws.String("vpc-id"), Values: []string{"vpc-a"}}},
	})
	require.NoError(t, err)
	require.Len(t, enis.NetworkInterfaces, 1)
	require.Equal(t, eni, aws.ToString(enis.NetworkInterfaces[0].NetworkInterfaceId))
	require.Equal(t, ec2types.NetworkInterfaceStatusAvailable, enis.NetworkInterfaces[0].Status)

	_, err = f.EC2.DeleteVolume(ctx, &ec2.DeleteVolumeInput{VolumeId: aws.String(vol)})
	require.NoError(t, err)
	_, err = f.EC2.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{NetworkInterfaceId: aws.String(eni)})
	require.NoError(t, err)
	require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
}

// TestFakeEC2InstanceTypeGPUInfo pins the GPU and vCPU data the eks AMI and
// vendor rules read. Mutation: report GpuInfo for every type -> the t3.medium
// row RED.
func TestFakeEC2InstanceTypeGPUInfo(t *testing.T) {
	f := New()
	f.Store.SeedInstanceTypeGPU("g6.xlarge", "NVIDIA", 1, 4)
	f.Store.SeedInstanceTypeArchs("g5g.2xlarge", ec2types.ArchitectureTypeArm64)
	f.Store.SeedInstanceTypeGPU("g5g.2xlarge", "NVIDIA", 1, 8)

	for _, tc := range []struct {
		instanceType string
		manufacturer string // "" means no GPU
		gpus, vcpus  int32
	}{
		{"g4dn.xlarge", "NVIDIA", 1, 4},
		{"g5.xlarge", "NVIDIA", 1, 4},
		{"g5g.xlarge", "NVIDIA", 1, 4},
		{"g4ad.xlarge", "AMD", 1, 4},
		{"p4d.24xlarge", "NVIDIA", 8, 96},
		{"t3.medium", "", 0, 2},
		{"m5.xlarge", "", 0, 2},
		{"g6.xlarge", "NVIDIA", 1, 4},
		{"g5g.2xlarge", "NVIDIA", 1, 8},
	} {
		t.Run(tc.instanceType, func(t *testing.T) {
			out, err := f.EC2.DescribeInstanceTypes(t.Context(), &ec2.DescribeInstanceTypesInput{
				InstanceTypes: []ec2types.InstanceType{ec2types.InstanceType(tc.instanceType)},
			})
			require.NoError(t, err)
			require.Len(t, out.InstanceTypes, 1)
			info := out.InstanceTypes[0]
			require.Equal(t, tc.vcpus, aws.ToInt32(info.VCpuInfo.DefaultVCpus))
			if tc.manufacturer == "" {
				require.Nil(t, info.GpuInfo)
				return
			}
			require.Len(t, info.GpuInfo.Gpus, 1)
			require.Equal(t, tc.manufacturer, aws.ToString(info.GpuInfo.Gpus[0].Manufacturer))
			require.Equal(t, tc.gpus, aws.ToInt32(info.GpuInfo.Gpus[0].Count))
		})
	}

	catalog, err := f.EC2.DescribeInstanceTypes(t.Context(), &ec2.DescribeInstanceTypesInput{})
	require.NoError(t, err)
	var names []string
	for _, info := range catalog.InstanceTypes {
		names = append(names, string(info.InstanceType))
	}
	require.Contains(t, names, "g4ad.xlarge", "g4ad.xlarge is in the no-filter catalog")
	// p4d.24xlarge stays out of the no-filter catalog: the aws provider's
	// TestCreate_RejectsUnsupportedInstanceType uses it as the type the region
	// does not offer. Filtered queries still describe it (permissive echo).
	require.NotContains(t, names, "p4d.24xlarge")
}

// TestSeedEKSEnvironment pins the seeded environment later tasks tear down.
// Mutation: skip the IGW -> RED.
func TestSeedEKSEnvironment(t *testing.T) {
	ctx := t.Context()
	f := New()
	s := f.SeedEKSEnvironment("us-east-1", "ci1-abc")

	require.Equal(t, map[string]int{
		"vpcs": 1, "subnets": 2, "internetgateways": 1, "routetables": 1, "securitygroups": 0, "instances": 0,
		"natgateways": 0, "addresses": 0, "networkinterfaces": 0, "loadbalancers": 0, "targetgroups": 0, "listeners": 0,
		"clusters": 1, "nodegroups": 1, "roles": 2, "volumes": 0, "classicloadbalancers": 0,
	}, f.Store.ResourceCounts())
	require.Equal(t, 0, f.Store.CallCount(), "seeding is not an API call")

	require.Equal(t, "us-east-1", s.Region)
	require.Equal(t, "ci1-abc", s.ClusterName)
	require.Equal(t, "arn:aws:eks:us-east-1:123456789012:cluster/ci1-abc", s.ClusterARN)
	require.Equal(t, "https://ci1-abc.fake-eks.local", s.Endpoint)
	require.Equal(t, "1.37", s.KubernetesVersion)
	require.Equal(t, []string{"ng"}, s.NodeGroups)
	require.Equal(t, "ci1-abc-eks-cluster", s.ClusterRoleName)
	require.Equal(t, "ci1-abc-eks-node", s.NodeRoleName)
	require.Len(t, s.SubnetIDs, 2)

	cluster, err := f.EKS.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(s.ClusterName)})
	require.NoError(t, err)
	require.Equal(t, ekstypes.ClusterStatusActive, cluster.Cluster.Status)
	require.Equal(t, s.VpcID, aws.ToString(cluster.Cluster.ResourcesVpcConfig.VpcId))
	require.Equal(t, s.SubnetIDs, cluster.Cluster.ResourcesVpcConfig.SubnetIds)
	require.Equal(t, "arn:aws:iam::123456789012:role/holodeck/ci1-abc-eks-cluster", aws.ToString(cluster.Cluster.RoleArn))
	ng, err := f.EKS.DescribeNodegroup(ctx, &eks.DescribeNodegroupInput{ClusterName: aws.String(s.ClusterName), NodegroupName: aws.String("ng")})
	require.NoError(t, err)
	require.Equal(t, ekstypes.NodegroupStatusActive, ng.Nodegroup.Status)
	require.Equal(t, "arn:aws:iam::123456789012:role/holodeck/ci1-abc-eks-node", aws.ToString(ng.Nodegroup.NodeRole))

	for _, tc := range []struct {
		role     string
		policies []string
	}{
		{s.ClusterRoleName, []string{"arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"}},
		{s.NodeRoleName, []string{
			"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
			"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
			"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly",
		}},
	} {
		role, err := f.IAM.GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(tc.role)})
		require.NoError(t, err)
		require.Equal(t, "/holodeck/", aws.ToString(role.Role.Path))
		tags := map[string]string{}
		for _, tag := range role.Role.Tags {
			tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
		}
		require.Equal(t, "ci1-abc", tags["holodeck.nvidia.com/cluster"])
		require.Equal(t, "us-east-1", tags["holodeck.nvidia.com/region"])
		require.Equal(t, "holodeck", tags["Project"])
		attached, err := f.IAM.ListAttachedRolePolicies(ctx, &iam.ListAttachedRolePoliciesInput{RoleName: aws.String(tc.role)})
		require.NoError(t, err)
		var arns []string
		for _, p := range attached.AttachedPolicies {
			arns = append(arns, aws.ToString(p.PolicyArn))
		}
		require.Equal(t, tc.policies, arns)
	}

	_, err = f.EC2.DescribeVpcs(ctx, &ec2.DescribeVpcsInput{VpcIds: []string{s.VpcID}})
	require.NoError(t, err)
	subnets, err := f.EC2.DescribeSubnets(ctx, &ec2.DescribeSubnetsInput{SubnetIds: s.SubnetIDs})
	require.NoError(t, err)
	require.Equal(t, "us-east-1a", aws.ToString(subnets.Subnets[0].AvailabilityZone))
	require.Equal(t, "us-east-1b", aws.ToString(subnets.Subnets[1].AvailabilityZone))
	igws, err := f.EC2.DescribeInternetGateways(ctx, &ec2.DescribeInternetGatewaysInput{InternetGatewayIds: []string{s.InternetGatewayID}})
	require.NoError(t, err)
	require.Equal(t, s.VpcID, aws.ToString(igws.InternetGateways[0].Attachments[0].VpcId))
	rts, err := f.EC2.DescribeRouteTables(ctx, &ec2.DescribeRouteTablesInput{RouteTableIds: []string{s.RouteTableID}})
	require.NoError(t, err)
	var associated []string
	for _, assoc := range rts.RouteTables[0].Associations {
		associated = append(associated, aws.ToString(assoc.SubnetId))
	}
	require.Equal(t, s.SubnetIDs, associated)

	// A second environment consumes a seeded endpoint like a created cluster.
	f.Store.SeedNextClusterEndpoint("https://127.0.0.1:6443", "Y2E=")
	require.Equal(t, "https://127.0.0.1:6443", f.SeedEKSEnvironment("us-east-1", "ci2-def").Endpoint)
}

// TestCallLogOrder pins the ordered call log the teardown-order tests read.
// Mutation: record counts only -> RED.
func TestCallLogOrder(t *testing.T) {
	f := New()
	out, err := f.EC2.CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
	require.NoError(t, err)
	_, err = f.EC2.DeleteVpc(t.Context(), &ec2.DeleteVpcInput{VpcId: out.Vpc.VpcId})
	require.NoError(t, err)

	log := f.Store.CallLog()
	require.Equal(t, []string{"CreateVpc", "DeleteVpc"}, log, "New records no calls of its own")
	require.Equal(t, 2, f.Store.CallCount())
	log[0] = "changed"
	require.Equal(t, "CreateVpc", f.Store.CallLog()[0], "CallLog returns a copy")

	// A repeated method counts every call, failed ones included.
	// Mutation: CallCount returns the number of distinct methods -> RED.
	_, err = f.EC2.DeleteVpc(t.Context(), &ec2.DeleteVpcInput{VpcId: out.Vpc.VpcId})
	require.EqualError(t, err, "InvalidVpcID.NotFound: resource "+aws.ToString(out.Vpc.VpcId)+" not found")
	require.Equal(t, []string{"CreateVpc", "DeleteVpc", "DeleteVpc"}, f.Store.CallLog())
	require.Equal(t, 3, f.Store.CallCount())
}
