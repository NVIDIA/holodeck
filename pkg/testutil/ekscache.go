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

package testutil

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
)

// The cache labels of internal/instances (InstanceLabelKey and
// InstanceProvisionedLabelKey). This package cannot import internal/instances:
// that package's tests import this one, so the import would be a cycle.
const (
	instanceLabelKey            = "holodeck-instance-id"
	instanceProvisionedLabelKey = "holodeck-instance-provisioned"
)

// WriteEKSCache writes the cache file <dir>/<id>.yaml that a successful eks
// create leaves for the environment whose status.eks is st:
// ValidEKSEnvironment with the labels holodeck-instance-id=<id> and
// holodeck-instance-provisioned=false (instances.ListInstances skips a file
// without the first), st as status.eks, and the conditions create writes
// last: Available True, reason v1alpha1.Created, message "EKS cluster
// <st.ClusterName> is active".
//
// The caller seeds st, usually with awsfake.(*Fake).SeedEKSEnvironment. This
// package cannot take the fake itself: internal/aws/awsfake's tests import
// this package, so importing awsfake here would be a cycle.
func WriteEKSCache(t testing.TB, dir, id string, st v1alpha1.EKSStatus) {
	t.Helper()
	env := ValidEKSEnvironment()
	env.Labels = map[string]string{
		instanceLabelKey:            id,
		instanceProvisionedLabelKey: "false",
	}
	env.Status.EKS = st.DeepCopy()
	env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionAvailable,
		"v1alpha1.Created", "EKS cluster "+st.ClusterName+" is active")
	require.NoError(t, envcache.Write(env, filepath.Join(dir, id+".yaml")))
}
