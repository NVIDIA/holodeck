/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

package ci

import (
	"fmt"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	"github.com/NVIDIA/holodeck/pkg/provider"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
)

// newProvider returns the provider of cfg with its cache in the checkpoint
// cp. An eks provider writes the kubeconfig to cp on create, and on delete
// finds every resource by the names in the cache's status.eks.
func (r *runner) newProvider(cfg *v1alpha1.Environment, cp *checkpoint.Checkpoint) (provider.Provider, error) {
	cacheFile := cp.Path(checkpoint.EnvironmentFile)
	switch cfg.Spec.Provider {
	case v1alpha1.ProviderAWS:
		p, err := aws.New(r.log, *cfg, cacheFile, r.awsOpts...)
		if err != nil {
			return nil, err
		}
		return p, nil
	case v1alpha1.ProviderEKS:
		opts := append([]eks.Option{eks.WithKubeconfigPath(cp.Path(kubeconfigFile))}, r.eksOpts...)
		p, err := eks.New(r.log, *cfg, cacheFile, opts...)
		if err != nil {
			return nil, err
		}
		return p, nil
	default:
		return nil, fmt.Errorf("provider %s not supported", cfg.Spec.Provider)
	}
}
