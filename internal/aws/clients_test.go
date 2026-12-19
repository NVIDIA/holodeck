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

package aws_test

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// TestEKSClientInterfaces pins the method set of each EKS-era client
// interface. Each method is one IAM action the CI policy must grant and one
// method every fake must implement, so the set changes only on purpose. The
// compile-time `var _ X = (*svc.Client)(nil)` check cannot catch a dropped
// method: the real client still satisfies a smaller interface.
// Mutation: drop DeleteNodegroup from EKSClient -> the EKSClient row is RED.
func TestEKSClientInterfaces(t *testing.T) {
	tests := []struct {
		name  string
		iface reflect.Type
		want  []string
	}{
		{
			name:  "EKSClient",
			iface: reflect.TypeFor[internalaws.EKSClient](),
			want: []string{"CreateCluster", "CreateNodegroup", "DeleteCluster", "DeleteNodegroup",
				"DescribeCluster", "DescribeNodegroup", "ListClusters", "ListNodegroups"},
		},
		{
			name:  "IAMClient",
			iface: reflect.TypeFor[internalaws.IAMClient](),
			want: []string{"AttachRolePolicy", "CreateRole", "DeleteRole", "DetachRolePolicy",
				"GetRole", "ListAttachedRolePolicies", "ListRoles"},
		},
		{
			name:  "ServiceQuotasClient",
			iface: reflect.TypeFor[internalaws.ServiceQuotasClient](),
			want:  []string{"GetServiceQuota"},
		},
		{
			name:  "ELBClient",
			iface: reflect.TypeFor[internalaws.ELBClient](),
			want:  []string{"DeleteLoadBalancer", "DescribeLoadBalancers", "DescribeTags"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := make([]string, 0, tc.iface.NumMethod())
			for i := range tc.iface.NumMethod() {
				got = append(got, tc.iface.Method(i).Name)
			}
			require.Equal(t, tc.want, got)
		})
	}
}
