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
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
)

// iamAccessDenied is the error IAM returns to a principal without the
// permission. IAM's query protocol uses the code AccessDenied, where EKS's
// JSON protocol uses AccessDeniedException (accessDenied).
func iamAccessDenied() error {
	return &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
}

// accessDeniedLookalike is a coded AWS API error that is not a denial but
// whose message says AccessDenied. Only a match on the exact error code
// tells it from accessDenied and iamAccessDenied: a match on the message, or
// on any API error, falls back on it.
func accessDeniedLookalike() error {
	return &smithy.GenericAPIError{Code: "ThrottlingException", Message: "AccessDenied lookalike"}
}

// stdoutMessages runs fn with os.Stdout redirected and returns the lines fn
// printed there, each without the color and emoji prefix that
// logger.Warning prints before a tab. logger.Warning prints to os.Stdout,
// not to the logger's Out, so a test that calls this must not run in
// parallel.
func stdoutMessages(t *testing.T, fn func()) []string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	copied := make(chan string)
	go func() {
		var b bytes.Buffer
		_, _ = io.Copy(&b, r)
		copied <- b.String()
	}()
	fn()
	os.Stdout = orig
	require.NoError(t, w.Close())
	out := <-copied
	require.NoError(t, r.Close())

	var msgs []string
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if _, msg, ok := strings.Cut(line, "\t"); ok {
			line = msg
		}
		msgs = append(msgs, line)
	}
	return msgs
}

// seedPlainVPC creates, through the fake, a VPC with one subnet in
// testRegion and no EKS cluster, tagged as an aws provider environment
// tags them, and returns its ID.
func seedPlainVPC(t *testing.T, f *awsfake.Fake) string {
	t.Helper()
	tags := []ec2types.TagSpecification{{Tags: []ec2types.Tag{
		{Key: aws.String("Name"), Value: aws.String("ci-plain")},
		{Key: aws.String("Project"), Value: aws.String("holodeck")},
	}}}
	vpc, err := f.EC2.CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16"), TagSpecifications: tags})
	require.NoError(t, err)
	_, err = f.EC2.CreateSubnet(t.Context(), &ec2.CreateSubnetInput{
		VpcId: vpc.Vpc.VpcId, CidrBlock: aws.String("10.0.1.0/24"),
		AvailabilityZone: aws.String(testRegion + "a"), TagSpecifications: tags,
	})
	require.NoError(t, err)
	return aws.ToString(vpc.Vpc.VpcId)
}

// TestDeleteVPCResourcesListClustersDenied: holodeck is open source and each
// user runs it with their own AWS identity, which may hold only the EC2 and
// ELB permissions cleanup needed before EKS support. When eks:ListClusters
// is denied, the cleanup of a VPC prints one warning naming the VPC and the
// permission and deletes the VPC as before. Any other ListClusters error
// still fails closed with nothing deleted, also a coded API error whose
// message says AccessDenied. The "allowed" row is the control: the same VPC
// with ListClusters allowed prints nothing.
// It captures os.Stdout, so it does not run in parallel.
// Mutations: return the AccessDenied as before -> the "denied" row fails
// with "list clusters" -> RED; fall back on any ListClusters error -> the
// "other error" row returns nil and the VPC is gone -> RED; fall back on any
// API error, or on a message that contains AccessDenied -> the "other coded
// error" row RED; drop the warning -> the "denied" row RED.
func TestDeleteVPCResourcesListClustersDenied(t *testing.T) {
	tests := []struct {
		name string
		// err is what ListClusters returns, or nil for no failure.
		err error
		// wantErr is DeleteVPCResources' error, after
		// "find and tear down eks clusters in <vpc>: "; "" means nil.
		wantErr string
		// warning is the one line printed, or "" for none.
		warning func(vpc string) string
	}{
		{name: "allowed"},
		{
			name: "denied",
			err:  accessDenied(),
			warning: func(vpc string) string {
				return "VPC " + vpc + ": eks:ListClusters is denied, so it is cleaned without looking for EKS clusters: " +
					"list clusters: api error AccessDeniedException: denied"
			},
		},
		{name: "other error", err: errors.New("injected"), wantErr: "list clusters: injected"},
		{
			name:    "other coded error",
			err:     accessDeniedLookalike(),
			wantErr: "list clusters: api error ThrottlingException: AccessDenied lookalike",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			vpc := seedPlainVPC(t, f)
			if tc.err != nil {
				f.Store.FailNext("ListClusters", tc.err)
			}
			c := newTestCleaner(t, f)

			var err error
			msgs := stdoutMessages(t, func() { err = c.DeleteVPCResources(t.Context(), vpc) })

			if tc.wantErr == "" {
				require.NoError(t, err)
				assert.True(t, f.Store.Empty(), "%v", f.Store.ResourceCounts())
				assert.Equal(t, 2, f.Store.CallsTo("DescribeInstances"), "the legacy steps did not run")
			} else {
				require.EqualError(t, err, "find and tear down eks clusters in "+vpc+": "+tc.wantErr)
				assert.Equal(t, counts(map[string]int{"vpcs": 1, "subnets": 1}), f.Store.ResourceCounts())
				assert.LessOrEqual(t, f.Store.CallsTo("DescribeInstances"), 1, "the legacy steps ran")
			}
			var want []string
			if tc.warning != nil {
				want = []string{tc.warning(vpc)}
			}
			assert.Equal(t, want, msgs)
			assert.Equal(t, 1, f.Store.CallsTo("ListClusters"))
		})
	}
}

// TestSweepOrphanEKSRolesListRolesDenied: when iam:ListRoles is denied, the
// sweep prints one warning and returns no role and no error, so the cleanup
// action succeeds for a principal with only the EC2 and ELB permissions. IAM
// returns the code AccessDenied. Any other ListRoles error still fails the
// sweep before any delete, also a coded API error whose message says
// AccessDenied.
// It captures os.Stdout, so it does not run in parallel.
// Mutations: return the AccessDenied as before -> the "denied" row RED; skip
// the sweep on any error -> the "other error" row returns nil -> RED; skip
// it on any API error, or on a message that contains AccessDenied -> the
// "other coded error" row RED; match only EKS's AccessDeniedException code
// -> the "denied" row RED.
func TestSweepOrphanEKSRolesListRolesDenied(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		wantErr string
		warning string
	}{
		{
			name:    "denied",
			err:     iamAccessDenied(),
			warning: "Skipping the orphaned EKS role sweep in " + testRegion + ": iam:ListRoles is denied: api error AccessDenied: denied",
		},
		{name: "other error", err: errors.New("injected"), wantErr: "list roles: injected"},
		{
			name:    "other coded error",
			err:     accessDeniedLookalike(),
			wantErr: "list roles: api error ThrottlingException: AccessDenied lookalike",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
			f := awsfake.New()
			for _, name := range []string{"a-orphan", "b-orphan"} {
				seedRole(t, f, now, testRole{
					name: name, path: "/holodeck/", cluster: name + "-cluster", region: testRegion, age: 7 * time.Hour,
				})
			}
			f.Store.FailNext("ListRoles", tc.err)
			c := newTestCleaner(t, f, cleanup.WithClock(func() time.Time { return now }))

			var deleted []string
			var err error
			msgs := stdoutMessages(t, func() { deleted, err = c.SweepOrphanEKSRoles(t.Context(), cleanup.OrphanRoleFloor) })

			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.wantErr)
			}
			assert.Nil(t, deleted)
			assert.Equal(t, []string{"a-orphan", "b-orphan"}, roleNames(f))
			assert.Zero(t, f.Store.CallsTo("GetRole"), "the sweep read a role")
			var want []string
			if tc.warning != "" {
				want = []string{tc.warning}
			}
			assert.Equal(t, want, msgs)
		})
	}
}
