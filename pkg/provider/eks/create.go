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

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
)

// Create provisions the environment in spec.eks.region. It refuses an
// environment without metadata.name before any call. Then it resolves the
// node groups' AMI types (read-only, so a rejection comes before anything is
// created), then creates the network, the IAM roles, the cluster and the
// node groups, waiting for each to be ACTIVE. When a node group has an
// NVIDIA AMI and spec.eks.devicePlugin.install is not false, it installs
// the NVIDIA device plugin and waits for it to be ready; with
// WithKubeconfigPath it writes the kubeconfig. Then it marks the cache
// Available. The cache records every ID as soon as its create call returns
// (checkpoint); on a failure everything it records is torn down (runSteps).
func (p *Provider) Create() error {
	// Every resource carries the environment name as its Name tag, and the
	// teardown checks ownership by it, refusing an empty one.
	if p.env.Name == "" {
		return fmt.Errorf("create eks environment %s: the environment has no metadata.name", p.clusterName)
	}
	ctx := context.Background()
	if err := p.ensureClients(ctx); err != nil {
		return fmt.Errorf("create eks environment %s: %w", p.clusterName, err)
	}

	st := &v1alpha1.EKSStatus{Region: p.region}
	var amiTypes map[string]ekstypes.AMITypes
	if err := p.runSteps(ctx, st,
		step{name: "AMI types", run: func(ctx context.Context, _ *v1alpha1.EKSStatus) error {
			resolved, err := p.resolveAMITypes(ctx)
			if err != nil {
				return fmt.Errorf("resolve AMI types: %w", err)
			}
			amiTypes = resolved
			return nil
		}},
		step{name: "network", run: func(ctx context.Context, st *v1alpha1.EKSStatus) error {
			zones, err := p.selectZones(ctx, nil)
			if err != nil {
				return fmt.Errorf("create network: %w", err)
			}
			return p.createNetwork(ctx, st, zones)
		}},
		step{name: "iam roles", run: p.createRoles},
		step{name: "cluster", run: p.createCluster},
		step{name: "node groups", run: func(ctx context.Context, st *v1alpha1.EKSStatus) error {
			return p.createNodegroups(ctx, st, amiTypes)
		}},
	); err != nil {
		return err
	}

	var finish []step
	if p.devicePluginWanted(amiTypes) {
		finish = append(finish, step{name: "nvidia device plugin", run: p.installDevicePlugin})
	}
	if p.kubeconfigPath != "" {
		finish = append(finish, step{name: "kubeconfig", run: func(ctx context.Context, st *v1alpha1.EKSStatus) error {
			return p.writeKubeconfig(ctx, p.kubeconfigPath, st.ClusterName, st.Region)
		}})
	}
	if err := p.runSteps(ctx, st, finish...); err != nil {
		return err
	}

	if err := p.writeCache(st, envcache.Conditions(v1alpha1.ConditionAvailable,
		"v1alpha1.Created", "EKS cluster "+p.clusterName+" is active")); err != nil {
		return p.rollback(ctx, st, fmt.Errorf("create eks environment %s: write cache: %w", p.clusterName, err))
	}
	p.log.Info("Created EKS environment %s", p.clusterName)
	return nil
}
