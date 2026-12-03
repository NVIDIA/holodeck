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
	"errors"
	"regexp"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// The managed policies the two roles get.
const (
	clusterPolicyARN = "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"
	workerPolicyARN  = "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy"
	cniPolicyARN     = "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy"
	ecrPolicyARN     = "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly"
)

// trustPolicy is the trust policy that lets service assume a role.
func trustPolicy(service string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
		`"Principal":{"Service":"` + service + `"},"Action":"sts:AssumeRole"}]}`
}

// TestCreateRoles: the cluster and node roles under /holodeck/, each trusting
// its service, with exactly its managed policies, tagged so the periodic
// sweep can match an orphan to its cluster and region, and named after the
// cluster, not the environment. Mutations: omit TagRegion -> RED; name the
// roles after the environment -> the WithClusterName row RED.
func TestCreateRoles(t *testing.T) {
	cases := []struct {
		name    string
		opts    []Option
		cluster string
	}{
		{name: "the cluster name defaults to the environment name", cluster: "test-eks"},
		{name: "WithClusterName names the roles", opts: []Option{WithClusterName("ci1-aaaa")}, cluster: "ci1-aaaa"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f, tc.opts...)
			st := &v1alpha1.EKSStatus{}
			require.NoError(t, p.createRoles(t.Context(), st))

			clusterRole, nodeRole := tc.cluster+"-eks-cluster", tc.cluster+"-eks-node"
			require.Equal(t, v1alpha1.EKSStatus{ClusterRoleName: clusterRole, NodeRoleName: nodeRole}, *st)
			require.Equal(t, []string{clusterRole, nodeRole}, sortedKeys(f.Store.Roles))
			for _, want := range []struct {
				role     string
				service  string
				policies []string
			}{
				{clusterRole, "eks.amazonaws.com", []string{clusterPolicyARN}},
				{nodeRole, "ec2.amazonaws.com", []string{workerPolicyARN, cniPolicyARN, ecrPolicyARN}},
			} {
				r := f.Store.Roles[want.role]
				require.Equal(t, "/holodeck/", aws.ToString(r.Path), want.role)
				require.JSONEq(t, trustPolicy(want.service), aws.ToString(r.AssumeRolePolicyDocument), want.role)
				require.Equal(t, want.policies, f.Store.AttachedPolicies[want.role], want.role)
				tags := map[string]string{}
				for _, tag := range r.Tags {
					tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
				}
				require.Equal(t, map[string]string{
					"holodeck.nvidia.com/cluster": tc.cluster,
					"holodeck.nvidia.com/region":  "us-west-2",
					"Project":                     "holodeck",
					"Environment":                 "cicd",
					"Name":                        "test-eks",
				}, map[string]string{
					"holodeck.nvidia.com/cluster": tags["holodeck.nvidia.com/cluster"],
					"holodeck.nvidia.com/region":  tags["holodeck.nvidia.com/region"],
					"Project":                     tags["Project"],
					"Environment":                 tags["Environment"],
					"Name":                        tags["Name"],
				}, want.role)
			}
		})
	}
}

// TestCreateRolesErrors: each call's failure is returned in its shape, and a
// role is recorded as soon as CreateRole returns, so the rollback deletes it.
// Mutations: record a role only after its policies attach -> the policy rows
// RED; drop any one error check -> its row RED.
func TestCreateRolesErrors(t *testing.T) {
	cases := []struct {
		name   string
		method string
		// passes is how many calls to method succeed before the failure.
		passes int
		want   string
	}{
		{"cluster role", "CreateRole", 0, "create iam roles: create role test-eks-eks-cluster: injected"},
		{"cluster role policy", "AttachRolePolicy", 0,
			"create iam roles: attach policy " + clusterPolicyARN + " to test-eks-eks-cluster: injected"},
		{"node role", "CreateRole", 1, "create iam roles: create role test-eks-eks-node: injected"},
		{"first node role policy", "AttachRolePolicy", 1,
			"create iam roles: attach policy " + workerPolicyARN + " to test-eks-eks-node: injected"},
		{"last node role policy", "AttachRolePolicy", 3,
			"create iam roles: attach policy " + ecrPolicyARN + " to test-eks-eks-node: injected"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			for range tc.passes {
				f.Store.FailNext(tc.method, nil)
			}
			f.Store.FailNext(tc.method, errors.New("injected"))
			p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f)
			st := &v1alpha1.EKSStatus{}

			require.EqualError(t, p.createRoles(t.Context(), st), tc.want)
			var recorded []string
			for _, role := range []string{st.ClusterRoleName, st.NodeRoleName} {
				if role != "" {
					recorded = append(recorded, role)
				}
			}
			require.Equal(t, sortedKeys(f.Store.Roles), recorded)
		})
	}
}

// TestCreateRoleTagValuesMatchIAMPattern (RF 2): IAM refuses a whole
// CreateRole when one tag value falls outside its tagValueType pattern
// [\p{L}\p{Z}\p{N}_.:/=+\-@]* (the IAM API model), and the GITHUB_ACTOR of a
// GitHub App, Dependabot's among them, is "<app>[bot]". Every rune outside
// the pattern becomes '_'; letters of any script, spaces and digits stay.
// Mutations: send the values as they are -> RED; keep only ASCII letters
// and digits -> the Branch value RED.
func TestCreateRoleTagValuesMatchIAMPattern(t *testing.T) {
	t.Setenv("GITHUB_ACTOR", "dependabot[bot]")
	t.Setenv("GITHUB_REF_NAME", "fix/\u00fcber #42")
	f := awsfake.New()
	p, _ := newTestProvider(t, testutil.ValidEKSEnvironment(), f)

	require.NoError(t, p.createRoles(t.Context(), &v1alpha1.EKSStatus{}))
	tagValue := regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$`)
	ins := inputs[*iam.CreateRoleInput](t, f, "CreateRole")
	require.Len(t, ins, 2)
	for _, in := range ins {
		role := aws.ToString(in.RoleName)
		tags := map[string]string{}
		for _, tag := range in.Tags {
			key, value := aws.ToString(tag.Key), aws.ToString(tag.Value)
			require.Regexp(t, tagValue, value, "%s: tag %s", role, key)
			tags[key] = value
		}
		require.Equal(t, "dependabot_bot_", tags["Actor"], role)
		require.Equal(t, "fix/\u00fcber _42", tags["Branch"], role)
	}
}
