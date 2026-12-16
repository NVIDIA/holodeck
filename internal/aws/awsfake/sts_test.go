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
	"bytes"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// TestCallerAccount: CallerAccount returns the account of the fake's
// caller, a changed account after SetAccount, and the call's error.
func TestCallerAccount(t *testing.T) {
	f := New()

	got, err := internalaws.CallerAccount(ctx, f.STS)
	require.NoError(t, err)
	require.Equal(t, "123456789012", got)

	f.Store.SetAccount("210987654321")
	got, err = internalaws.CallerAccount(ctx, f.STS)
	require.NoError(t, err)
	require.Equal(t, "210987654321", got)

	f.Store.FailNext("GetCallerIdentity", errors.New("injected"))
	_, err = internalaws.CallerAccount(ctx, f.STS)
	require.EqualError(t, err, "get caller identity: injected")
	require.Equal(t, 3, f.Store.CallsTo("GetCallerIdentity"))
}

// TestSaveLoadKeepsResourcesAndIDs: a fake loaded from a saved one holds
// the same resources and account, and issues IDs after the saved ones, so a
// second process continues where the first stopped.
func TestSaveLoadKeepsResourcesAndIDs(t *testing.T) {
	f := New()
	vpc, err := f.EC2.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
	require.NoError(t, err)
	_, err = f.IAM.CreateRole(ctx, &iam.CreateRoleInput{
		RoleName: aws.String("r"), Path: aws.String("/holodeck/"), AssumeRolePolicyDocument: aws.String("{}"),
	})
	require.NoError(t, err)
	st := f.SeedEKSEnvironment("us-west-2", "c1")
	f.Store.SetAccount("210987654321")

	var buf bytes.Buffer
	require.NoError(t, f.Save(&buf))
	g, err := Load(&buf)
	require.NoError(t, err)

	require.Equal(t, f.Store.ResourceCounts(), g.Store.ResourceCounts())
	require.Contains(t, g.Store.Vpcs, aws.ToString(vpc.Vpc.VpcId))
	require.Contains(t, g.Store.Clusters, "c1")
	require.Equal(t, st.VpcID, aws.ToString(g.Store.Clusters["c1"].ResourcesVpcConfig.VpcId))
	require.Equal(t, []string{"arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"}, g.Store.AttachedPolicies["c1-eks-cluster"])
	account, err := internalaws.CallerAccount(ctx, g.STS)
	require.NoError(t, err)
	require.Equal(t, "210987654321", account)
	require.Zero(t, g.Store.CallCount()-1, "a loaded fake starts a new call log")

	next, err := g.EC2.CreateVpc(ctx, &ec2.CreateVpcInput{CidrBlock: aws.String("10.1.0.0/16")})
	require.NoError(t, err)
	require.NotContains(t, f.Store.Vpcs, aws.ToString(next.Vpc.VpcId), "an ID the first process issued")
}
