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

package cleanup_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
)

// losers maps a delete method of the fake clients to the NotFound error AWS
// returns to a caller that another caller beat to the delete.
type losers map[string]error

// lose serves one call to method. When l names method, the fake first serves
// the call for the caller that won the race, so the resource is gone, and the
// call then returns l's NotFound error. Every other method is passed through.
func lose[O any](l losers, method string, call func() (*O, error)) (*O, error) {
	notFound, ok := l[method]
	if !ok {
		return call()
	}
	if _, err := call(); err != nil {
		return nil, err
	}
	return nil, notFound
}

// racedEC2, racedEKS and racedIAM are the fake clients with every delete the
// EKS teardown makes served through lose.
type racedEC2 struct {
	*awsfake.FakeEC2
	losers
}

func (c racedEC2) DeleteVolume(ctx context.Context, in *ec2.DeleteVolumeInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteVolumeOutput, error) {
	return lose(c.losers, "DeleteVolume", func() (*ec2.DeleteVolumeOutput, error) {
		return c.FakeEC2.DeleteVolume(ctx, in, opts...)
	})
}

func (c racedEC2) DeleteNetworkInterface(ctx context.Context, in *ec2.DeleteNetworkInterfaceInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteNetworkInterfaceOutput, error) {
	return lose(c.losers, "DeleteNetworkInterface", func() (*ec2.DeleteNetworkInterfaceOutput, error) {
		return c.FakeEC2.DeleteNetworkInterface(ctx, in, opts...)
	})
}

func (c racedEC2) DetachInternetGateway(ctx context.Context, in *ec2.DetachInternetGatewayInput,
	opts ...func(*ec2.Options)) (*ec2.DetachInternetGatewayOutput, error) {
	return lose(c.losers, "DetachInternetGateway", func() (*ec2.DetachInternetGatewayOutput, error) {
		return c.FakeEC2.DetachInternetGateway(ctx, in, opts...)
	})
}

func (c racedEC2) DeleteInternetGateway(ctx context.Context, in *ec2.DeleteInternetGatewayInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteInternetGatewayOutput, error) {
	return lose(c.losers, "DeleteInternetGateway", func() (*ec2.DeleteInternetGatewayOutput, error) {
		return c.FakeEC2.DeleteInternetGateway(ctx, in, opts...)
	})
}

func (c racedEC2) DisassociateRouteTable(ctx context.Context, in *ec2.DisassociateRouteTableInput,
	opts ...func(*ec2.Options)) (*ec2.DisassociateRouteTableOutput, error) {
	return lose(c.losers, "DisassociateRouteTable", func() (*ec2.DisassociateRouteTableOutput, error) {
		return c.FakeEC2.DisassociateRouteTable(ctx, in, opts...)
	})
}

func (c racedEC2) DeleteRouteTable(ctx context.Context, in *ec2.DeleteRouteTableInput,
	opts ...func(*ec2.Options)) (*ec2.DeleteRouteTableOutput, error) {
	return lose(c.losers, "DeleteRouteTable", func() (*ec2.DeleteRouteTableOutput, error) {
		return c.FakeEC2.DeleteRouteTable(ctx, in, opts...)
	})
}

type racedEKS struct {
	*awsfake.FakeEKS
	losers
}

func (c racedEKS) DeleteNodegroup(ctx context.Context, in *eks.DeleteNodegroupInput,
	opts ...func(*eks.Options)) (*eks.DeleteNodegroupOutput, error) {
	return lose(c.losers, "DeleteNodegroup", func() (*eks.DeleteNodegroupOutput, error) {
		return c.FakeEKS.DeleteNodegroup(ctx, in, opts...)
	})
}

func (c racedEKS) DeleteCluster(ctx context.Context, in *eks.DeleteClusterInput,
	opts ...func(*eks.Options)) (*eks.DeleteClusterOutput, error) {
	return lose(c.losers, "DeleteCluster", func() (*eks.DeleteClusterOutput, error) {
		return c.FakeEKS.DeleteCluster(ctx, in, opts...)
	})
}

type racedIAM struct {
	*awsfake.FakeIAM
	losers
}

func (c racedIAM) DetachRolePolicy(ctx context.Context, in *iam.DetachRolePolicyInput,
	opts ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	return lose(c.losers, "DetachRolePolicy", func() (*iam.DetachRolePolicyOutput, error) {
		return c.FakeIAM.DetachRolePolicy(ctx, in, opts...)
	})
}

func (c racedIAM) DeleteRole(ctx context.Context, in *iam.DeleteRoleInput,
	opts ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	return lose(c.losers, "DeleteRole", func() (*iam.DeleteRoleOutput, error) {
		return c.FakeIAM.DeleteRole(ctx, in, opts...)
	})
}

// TestTeardownEKSTreatsDeleteNotFoundAsDone: in each row, one delete the
// teardown makes loses a race with another caller (a second `holodeck
// delete`, the Action's post step or the periodic sweep): the resource is
// gone and every call of that delete returns its service's NotFound. The
// teardown reads that as done, goes on, and ends nil with the store empty.
// The "gone" gateway row is a gateway detached and deleted by the other
// caller, so both of its calls lose.
// Mutations: drop the NotFound tolerance of any one delete (DeleteCluster,
// DeleteNodegroup, DeleteVolume, DetachRolePolicy, DeleteRole,
// DeleteNetworkInterface, either DetachInternetGateway code,
// DeleteInternetGateway, DisassociateRouteTable, DeleteRouteTable) -> its row
// ends with that call's NotFound error -> RED.
func TestTeardownEKSTreatsDeleteNotFoundAsDone(t *testing.T) {
	t.Parallel()
	ec2Err := func(code string) error { return &smithy.GenericAPIError{Code: code, Message: "gone"} }
	eksNotFound := &ekstypes.ResourceNotFoundException{Message: aws.String("gone")}
	iamNotFound := &iamtypes.NoSuchEntityException{Message: aws.String("gone")}
	igwNotFound := ec2Err("InvalidInternetGatewayID.NotFound")
	tests := []struct {
		name   string
		losers losers
	}{
		{"DeleteNodegroup", losers{"DeleteNodegroup": eksNotFound}},
		{"DeleteCluster", losers{"DeleteCluster": eksNotFound}},
		{"DeleteVolume", losers{"DeleteVolume": ec2Err("InvalidVolume.NotFound")}},
		{"DetachRolePolicy", losers{"DetachRolePolicy": iamNotFound}},
		{"DeleteRole", losers{"DeleteRole": iamNotFound}},
		{"DeleteNetworkInterface", losers{"DeleteNetworkInterface": ec2Err("InvalidNetworkInterfaceID.NotFound")}},
		{"DetachInternetGateway not attached", losers{"DetachInternetGateway": ec2Err("Gateway.NotAttached")}},
		{"DetachInternetGateway gone", losers{"DetachInternetGateway": igwNotFound, "DeleteInternetGateway": igwNotFound}},
		{"DeleteInternetGateway", losers{"DeleteInternetGateway": igwNotFound}},
		{"DisassociateRouteTable", losers{"DisassociateRouteTable": ec2Err("InvalidAssociationID.NotFound")}},
		{"DeleteRouteTable", losers{"DeleteRouteTable": ec2Err("InvalidRouteTableID.NotFound")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			f.Store.StrictDependencies()
			// The winner's delete takes effect at once: AWS reports NotFound
			// only for a node group or cluster that is gone, not DELETING.
			f.Store.SeedEKSTransitions(1, 0)
			s := f.SeedEKSEnvironment(testRegion, testCluster)
			seedWorkload(t, f, s)
			f.Store.SeedNetworkInterface(s.VpcID, ec2types.NetworkInterfaceStatusAvailable)
			c := newTestCleaner(t, f,
				cleanup.WithEC2Client(racedEC2{f.EC2, tc.losers}),
				cleanup.WithEKSClient(racedEKS{f.EKS, tc.losers}),
				cleanup.WithIAMClient(racedIAM{f.IAM, tc.losers}),
			)

			require.NoError(t, c.TeardownEKS(t.Context(), &s, testCluster))
			require.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
			for method := range tc.losers {
				assert.NotZero(t, f.Store.CallsTo(method), "%s was never called", method)
			}
		})
	}
}
