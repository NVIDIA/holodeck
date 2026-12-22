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

package aws

import (
	"context"
	"fmt"
	"slices"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// callerAccount returns the AWS account the provider's credentials belong
// to.
func (p *Provider) callerAccount() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), apiCallTimeout)
	defer cancel()
	return internalaws.CallerAccount(ctx, p.sts)
}

// recordTarget writes to the cache file the region the provider acts in and
// the account its credentials belong to, with a progressing condition that
// carries message. Create and CreateCluster call it before they make any
// resource, and stop when it fails: Delete acts only in the region and
// account the cache file records (checkTarget).
func (p *Provider) recordTarget(cache *AWS, message string) error {
	account, err := p.callerAccount()
	if err != nil {
		return fmt.Errorf("create aws environment: %w", err)
	}
	cache.Region, cache.AccountID = p.region, account
	if err := p.updateProgressingCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", message); err != nil {
		return fmt.Errorf("create aws environment: record region %s and account %s in the cache file: %w",
			p.region, account, err)
	}
	return nil
}

// checkTarget refuses a provider that acts in another region than the
// cache file records, before any request, or whose credentials belong to
// another account than it records, before any request but
// GetCallerIdentity. A cache file an earlier holodeck wrote records
// neither and passes; Delete then refuses it when none of its resources
// exists (checkFound).
func (p *Provider) checkTarget(cache *AWS) error {
	if cache.Region != "" && cache.Region != p.region {
		return fmt.Errorf("the cache file records region %s, this provider acts in region %s; no resources were deleted",
			cache.Region, p.region)
	}
	if cache.AccountID == "" {
		return nil
	}
	account, err := p.callerAccount()
	if err != nil {
		return err
	}
	if account != cache.AccountID {
		return fmt.Errorf("the cache file records account %s in region %s, the credentials belong to account %s; no resources were deleted",
			cache.AccountID, p.region, account)
	}
	return nil
}

// recordsTarget reports whether cache records both the region and the
// account the environment was created in.
func recordsTarget(cache *AWS) bool {
	return cache.Region != "" && cache.AccountID != ""
}

// foundAny reports whether verifyRecordedResources found any resource.
func foundAny(owned *ownedResources) bool {
	return len(describedIDs(&owned.cache)) > 0 || len(owned.instanceIDs) > 0 || owned.nlb != nil
}

// checkFound refuses a cache file that lacks the region or the account
// when it records resources and none of them exists in the region and
// account the provider acts in. Its resources may live in another region or
// account, and a delete that reported success would drop the only record
// of them. owned is what verifyRecordedResources found of what cache and
// cluster record.
func (p *Provider) checkFound(cache *AWS, cluster *v1alpha1.ClusterStatus, owned *ownedResources) error {
	if recordsTarget(cache) {
		return nil
	}
	recorded := len(describedIDs(cache)) > 0 || len(recordedInstanceIDs(cache, cluster)) > 0 ||
		(cluster != nil && cluster.LoadBalancerDNS != "")
	if !recorded || foundAny(owned) {
		return nil
	}
	account, err := p.callerAccount()
	if err != nil {
		account = fmt.Sprintf("unknown (%v)", err)
	}
	return fmt.Errorf("none of the resources the cache file records exist in region %s of account %s, "+
		"and the cache file does not record the region and account the environment was created in: "+
		"if it was created in another region or account, rerun with AWS_REGION set to its region and credentials of its account; "+
		"if its resources were already deleted, remove the cache file %s",
		p.region, account, p.cacheFile)
}

// recordFound writes to the cache file, before Delete changes anything, the
// region the provider acts in and the account its credentials belong to,
// when the cache file lacks either and Delete found one of its resources
// there. A delete that fails after it removed some of them then leaves a
// cache file that checkTarget binds to that region and account, and whose
// retry checkFound does not refuse once the rest is gone.
func (p *Provider) recordFound(cache *AWS, owned *ownedResources) error {
	if recordsTarget(cache) || !foundAny(owned) {
		return nil
	}
	account, err := p.callerAccount()
	if err != nil {
		return fmt.Errorf("%w; no resources were deleted", err)
	}
	status := &p.Environment.Status
	status.Properties = slices.DeleteFunc(status.Properties, func(prop v1alpha1.Properties) bool {
		return prop.Name == RegionName || prop.Name == AccountID
	})
	status.Properties = append(status.Properties,
		v1alpha1.Properties{Name: RegionName, Value: p.region},
		v1alpha1.Properties{Name: AccountID, Value: account})
	if err := update(p.DeepCopy(), p.cacheFile); err != nil {
		return fmt.Errorf("record region %s and account %s in the cache file: %w; no resources were deleted",
			p.region, account, err)
	}
	return nil
}

// describedIDs returns the IDs in cache, other than instance IDs, that
// verifyRecordedResources describes and clears when the resource is gone.
func describedIDs(cache *AWS) []string {
	var ids []string
	for _, id := range []string{
		cache.Vpcid, cache.Subnetid, cache.PublicSubnetid, cache.InternetGwid,
		cache.RouteTable, cache.PublicRouteTable, cache.SecurityGroupid,
		cache.CPSecurityGroupid, cache.WorkerSecurityGroupid, cache.NatGatewayid,
	} {
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
