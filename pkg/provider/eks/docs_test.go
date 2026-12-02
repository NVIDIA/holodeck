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
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// These tests read the repository's documents; they construct no AWS client.

const (
	ciPolicyPath = "../../../docs/iam/holodeck-eks-ci-policy.json"
	examplesDir  = "../../../examples/"
)

// iamPolicy is the subset of the IAM policy grammar the CI policy may use.
// Decoding rejects unknown elements, so NotAction, NotResource or Principal,
// each of which would widen the grant, fail the load.
type iamPolicy struct {
	Version   string         `json:"Version"`
	Statement []iamStatement `json:"Statement"`
}

type iamStatement struct {
	Sid       string        `json:"Sid"`
	Effect    string        `json:"Effect"`
	Action    stringList    `json:"Action"`
	Resource  stringList    `json:"Resource"`
	Condition iamConditions `json:"Condition"`
}

// iamConditions maps an operator to its condition keys and their values, as
// in {"StringEquals": {"aws:RequestTag/Project": "holodeck"}}.
type iamConditions map[string]map[string]stringList

// stringList decodes an IAM element that is a string or a list of strings.
// IAM treats "a" and ["a"] alike, and so does the decoded value.
type stringList []string

func (l *stringList) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*l = stringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*l = many
	return nil
}

func loadCIPolicy(t *testing.T) iamPolicy {
	t.Helper()
	data, err := os.ReadFile(ciPolicyPath)
	require.NoError(t, err)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p iamPolicy
	require.NoError(t, dec.Decode(&p))
	require.Equal(t, "2012-10-17", p.Version)
	return p
}

// onlyStatementWith returns the one statement that grants action. A second
// statement holding the same action would grant it without the first one's
// resource scope or condition, so more than one fails the test.
func onlyStatementWith(t *testing.T, p iamPolicy, action string) iamStatement {
	t.Helper()
	var sids []string
	var found iamStatement
	for _, st := range p.Statement {
		if slices.Contains(st.Action, action) {
			sids = append(sids, st.Sid)
			found = st
		}
	}
	require.Len(t, sids, 1, "statements holding %s: %v", action, sids)
	return found
}

// TestIAMPolicyCoversClients requires every method of the AWS client
// interfaces Holodeck calls through to be an allowed action, and no action to
// be a wildcard. Mutation: delete "eks:DescribeNodegroup" from the policy ->
// the EKSClient row lists it as missing -> RED.
func TestIAMPolicyCoversClients(t *testing.T) {
	t.Parallel()

	p := loadCIPolicy(t)

	allowed := map[string]bool{}
	var wildcards []string
	for _, st := range p.Statement {
		for _, a := range st.Action {
			if strings.Contains(a, "*") {
				wildcards = append(wildcards, st.Sid+": "+a)
			}
			if st.Effect == "Allow" {
				allowed[a] = true
			}
		}
	}
	require.Empty(t, wildcards)

	clients := []struct {
		prefix string
		iface  reflect.Type
	}{
		{"ec2", reflect.TypeOf((*internalaws.EC2Client)(nil)).Elem()},
		{"elasticloadbalancing", reflect.TypeOf((*internalaws.ELBv2Client)(nil)).Elem()},
		{"elasticloadbalancing", reflect.TypeOf((*internalaws.ELBClient)(nil)).Elem()},
		{"ssm", reflect.TypeOf((*internalaws.SSMClient)(nil)).Elem()},
		{"eks", reflect.TypeOf((*internalaws.EKSClient)(nil)).Elem()},
		{"iam", reflect.TypeOf((*internalaws.IAMClient)(nil)).Elem()},
		{"servicequotas", reflect.TypeOf((*internalaws.ServiceQuotasClient)(nil)).Elem()},
	}
	for _, c := range clients {
		t.Run(c.iface.Name(), func(t *testing.T) {
			t.Parallel()
			require.Positive(t, c.iface.NumMethod())
			var missing []string
			for i := range c.iface.NumMethod() {
				action := c.prefix + ":" + c.iface.Method(i).Name
				if !allowed[action] {
					missing = append(missing, action)
				}
			}
			require.Empty(t, missing, "actions missing from %s", ciPolicyPath)
		})
	}
}

// TestIAMPolicyConditions pins the statement, resource and condition of every
// action the policy scopes. Mutations, each RED: drop the iam:PolicyARN
// condition (a /holodeck/ role could get AdministratorAccess); drop
// iam:PassedToService; scope iam:ListRoles to role/holodeck/* (ListRoles has
// no resource type, so the grant would never match); add an
// aws:ResourceTag condition to the describe statement (a missing cluster's
// NotFound would turn into AccessDenied and break idempotent delete); drop
// aws:ResourceTag from eks:CreateNodegroup (node groups could join any
// cluster in the account); widen ssm:GetParameter to "*" (the account's
// SecureString parameters become readable).
func TestIAMPolicyConditions(t *testing.T) {
	t.Parallel()

	p := loadCIPolicy(t)

	holodeckRoles := stringList{"arn:aws:iam::ACCOUNT_ID:role/holodeck/*"}
	everything := stringList{"*"}
	// Holodeck reads only the public /aws/service/ AMI parameters, whose ARNs
	// have an empty account field. On "*", ssm:GetParameter would also read
	// and decrypt the account's own SecureString parameters.
	publicParameters := stringList{"arn:aws:ssm:*::parameter/aws/service/*"}
	serviceLinkedRoles := stringList{
		"arn:aws:iam::ACCOUNT_ID:role/aws-service-role/eks.amazonaws.com/AWSServiceRoleForAmazonEKS",
		"arn:aws:iam::ACCOUNT_ID:role/aws-service-role/eks-nodegroup.amazonaws.com/AWSServiceRoleForAmazonEKSNodegroup",
	}
	requestTagged := iamConditions{
		"StringEquals": {"aws:RequestTag/Project": {"holodeck"}},
	}
	resourceTagged := iamConditions{
		"StringEquals": {"aws:ResourceTag/Project": {"holodeck"}},
	}
	// CreateNodegroup is authorized against the cluster, so the resource
	// tag is the cluster's: without it the principal could add node groups
	// to any cluster in the account by tagging only the request.
	requestAndClusterTagged := iamConditions{
		"StringEquals": {
			"aws:RequestTag/Project":  {"holodeck"},
			"aws:ResourceTag/Project": {"holodeck"},
		},
	}
	managedPolicies := iamConditions{
		"ArnEquals": {"iam:PolicyARN": {
			"arn:aws:iam::aws:policy/AmazonEKSClusterPolicy",
			"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
			"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
			"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly",
		}},
	}
	passedToEKS := iamConditions{
		"StringEquals": {"iam:PassedToService": {"eks.amazonaws.com"}},
	}
	eksServiceNames := iamConditions{
		"StringEquals": {"iam:AWSServiceName": {
			"eks.amazonaws.com",
			"eks-nodegroup.amazonaws.com",
		}},
	}

	tests := []struct {
		action    string
		sid       string
		resource  stringList
		condition iamConditions
	}{
		{"iam:CreateRole", "IAMRoleWrite", holodeckRoles, requestTagged},
		{"iam:TagRole", "IAMRoleWrite", holodeckRoles, requestTagged},
		{"iam:AttachRolePolicy", "IAMRolePolicies", holodeckRoles, managedPolicies},
		{"iam:DetachRolePolicy", "IAMRolePolicies", holodeckRoles, managedPolicies},
		{"iam:PassRole", "IAMPassRole", holodeckRoles, passedToEKS},
		{"iam:GetRole", "IAMRoleReadDelete", holodeckRoles, nil},
		{"iam:ListAttachedRolePolicies", "IAMRoleReadDelete", holodeckRoles, nil},
		{"iam:DeleteRole", "IAMRoleReadDelete", holodeckRoles, nil},
		{"iam:ListRoles", "IAMList", everything, nil},
		{"iam:CreateServiceLinkedRole", "IAMServiceLinked", serviceLinkedRoles, eksServiceNames},
		{"eks:CreateCluster", "EKSCreate", everything, requestTagged},
		{"eks:CreateNodegroup", "EKSCreateNodegroup", everything, requestAndClusterTagged},
		{"eks:TagResource", "EKSCreate", everything, requestTagged},
		{"eks:DeleteCluster", "EKSDelete", everything, resourceTagged},
		{"eks:DeleteNodegroup", "EKSDelete", everything, resourceTagged},
		{"eks:DescribeCluster", "EKSRead", everything, nil},
		{"eks:DescribeNodegroup", "EKSRead", everything, nil},
		{"eks:ListNodegroups", "EKSRead", everything, nil},
		{"eks:ListClusters", "EKSRead", everything, nil},
		{"ssm:GetParameter", "SSM", publicParameters, nil},
	}
	for _, tt := range tests {
		t.Run(tt.action, func(t *testing.T) {
			t.Parallel()
			st := onlyStatementWith(t, p, tt.action)
			require.Equal(t, tt.sid, st.Sid)
			require.Equal(t, "Allow", st.Effect)
			require.Equal(t, tt.resource, st.Resource)
			require.Equal(t, tt.condition, st.Condition)
		})
	}
}

// TestExamplesValidate requires the EKS examples to decode strictly into an
// Environment and to pass Validate. Mutation: misspell a field in an example
// (instanceType -> instanceTyp) -> the strict decode fails -> RED.
func TestExamplesValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		file       string
		nodeGroups []string // name=instanceType, in file order
	}{
		{"eks_cpu.yaml", []string{"cpu=t3.medium"}},
		{"eks_gpu.yaml", []string{"cpu=t3.medium", "gpu=g4dn.xlarge"}},
	}
	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile(examplesDir + tt.file)
			require.NoError(t, err)

			var env v1alpha1.Environment
			require.NoError(t, yaml.UnmarshalStrict(data, &env))
			require.NoError(t, env.Validate())
			require.Equal(t, v1alpha1.ProviderEKS, env.Spec.Provider)

			var groups []string
			for _, ng := range env.Spec.EKS.NodeGroups {
				groups = append(groups, ng.Name+"="+ng.InstanceType)
			}
			require.Equal(t, tt.nodeGroups, groups)
		})
	}
}
