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

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
)

// Delete tears down the environment the cache file records. Names, IDs and
// the region come from the cache's status.eks, never from the environment
// the provider was built with: the Action's post step draws a new name for
// it (setCfgName), and AWS_REGION may name another region. When the cache
// records a VPC but no cluster, the clusters in that VPC are torn down too
// (cleanup's TeardownEKS). Every teardown step treats NotFound as done, so a
// Delete after a partial failure finishes the teardown. On success the cache
// keeps status.eks and says Terminated; on failure it is left as it was.
func (p *Provider) Delete() error {
	ctx := context.Background()
	env, err := envcache.Read(p.cacheFile)
	if err != nil {
		return fmt.Errorf("delete eks environment: %w", err)
	}
	st := env.Status.EKS
	if st == nil || st.Region == "" {
		return fmt.Errorf("delete eks environment: %s records no status.eks.region", p.cacheFile)
	}

	p.region = st.Region
	if err := p.ensureClients(ctx); err != nil {
		return fmt.Errorf("delete eks environment %s: %w", st.ClusterName, err)
	}
	if err := p.teardown(ctx, st); err != nil {
		return fmt.Errorf("delete eks environment %s: %w", st.ClusterName, err)
	}

	env.Status.Conditions = envcache.Conditions(v1alpha1.ConditionTerminated,
		"v1alpha1.Terminated", "EKS resources have been terminated")
	if err := envcache.Write(env, p.cacheFile); err != nil {
		return fmt.Errorf("delete eks environment %s: %w", st.ClusterName, err)
	}
	p.log.Info("Deleted EKS environment %s", st.ClusterName)
	return nil
}
