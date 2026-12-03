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
	"fmt"
	"strings"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// eksRole is one of the two IAM roles an eks environment uses.
type eksRole struct {
	name string
	// service is the AWS service the trust policy lets assume the role.
	service  string
	policies []string
	// recorded is the status field that holds the role name.
	recorded *string
	// arn receives the role ARN CreateRole returns.
	arn *string
}

// assumeRolePolicy returns the IAM trust policy that lets service, one of
// the AWS service principals above, assume a role.
func assumeRolePolicy(service string) string {
	return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
		`"Principal":{"Service":"` + service + `"},"Action":"sts:AssumeRole"}]}`
}

// createRoles creates the cluster role, trusted by eks.amazonaws.com with
// AmazonEKSClusterPolicy, and the node role, trusted by ec2.amazonaws.com
// with the worker node, CNI and ECR read-only policies. Both live under
// RolePath and carry the standard tags plus TagCluster and TagRegion, so the
// periodic sweep can match an orphan to its cluster. A role name goes into
// st, and st into the cache file (checkpoint), as soon as CreateRole
// returns.
func (p *Provider) createRoles(ctx context.Context, st *v1alpha1.EKSStatus) error {
	roles := []eksRole{
		{
			name:     ClusterRoleName(p.clusterName),
			service:  "eks.amazonaws.com",
			policies: []string{"arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"},
			recorded: &st.ClusterRoleName,
			arn:      &p.clusterRoleARN,
		},
		{
			name:    NodeRoleName(p.clusterName),
			service: "ec2.amazonaws.com",
			policies: []string{
				"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
				"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
				"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly",
			},
			recorded: &st.NodeRoleName,
			arn:      &p.nodeRoleARN,
		},
	}
	for _, r := range roles {
		if err := p.createRole(ctx, st, r); err != nil {
			return fmt.Errorf("create iam roles: %w", err)
		}
	}
	return nil
}

// createRole creates r, records its name in st, writes st to the cache file
// and keeps the role's ARN, then attaches its policies.
func (p *Provider) createRole(ctx context.Context, st *v1alpha1.EKSStatus, r eksRole) error {
	out, err := p.iam.CreateRole(ctx, &iam.CreateRoleInput{
		RoleName:                 aws.String(r.name),
		Path:                     aws.String(RolePath),
		AssumeRolePolicyDocument: aws.String(assumeRolePolicy(r.service)),
		Tags:                     p.roleTags(),
	})
	if err != nil {
		return fmt.Errorf("create role %s: %w", r.name, err)
	}
	*r.recorded = r.name
	*r.arn = aws.ToString(out.Role.Arn)
	if err := p.checkpoint(st, "iam role "+r.name); err != nil {
		return err
	}
	p.log.Info("Created IAM role %s", r.name)

	for _, arn := range r.policies {
		if _, err := p.iam.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{
			RoleName:  aws.String(r.name),
			PolicyArn: aws.String(arn),
		}); err != nil {
			return fmt.Errorf("attach policy %s to %s: %w", arn, r.name, err)
		}
	}
	return nil
}

// roleTags returns the standard tags plus TagCluster and TagRegion, each
// value made IAM-valid (iamTagValue).
func (p *Provider) roleTags() []iamtypes.Tag {
	std := p.standardTags()
	tags := make([]iamtypes.Tag, 0, len(std)+2)
	for _, t := range std {
		tags = append(tags, iamtypes.Tag{Key: aws.String(t.Key), Value: aws.String(iamTagValue(t.Value))})
	}
	return append(tags,
		iamtypes.Tag{Key: aws.String(TagCluster), Value: aws.String(iamTagValue(p.clusterName))},
		iamtypes.Tag{Key: aws.String(TagRegion), Value: aws.String(iamTagValue(p.region))},
	)
}

// iamTagValue returns v with every rune outside IAM's tag value pattern,
// [\p{L}\p{Z}\p{N}_.:/=+\-@]*, replaced by '_'. IAM refuses a whole
// CreateRole over one such value, and the standard tags carry free text
// from the GitHub context: the GITHUB_ACTOR of a GitHub App is
// "<app>[bot]". EC2 and EKS tag values have no such pattern, so only the
// role tags go through it. A valid cluster name or region is unchanged.
func iamTagValue(v string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.Is(unicode.Z, r) || unicode.IsNumber(r) || strings.ContainsRune("_.:/=+-@", r) {
			return r
		}
		return '_'
	}, v)
}
