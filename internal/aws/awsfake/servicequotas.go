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

package awsfake

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// FakeServiceQuotas is an in-memory implementation of
// internalaws.ServiceQuotasClient over seeded quota values.
type FakeServiceQuotas struct {
	store *Store
}

var _ internalaws.ServiceQuotasClient = (*FakeServiceQuotas)(nil)

func quotaKey(serviceCode, quotaCode string) string { return serviceCode + "/" + quotaCode }

// SeedServiceQuota sets the value GetServiceQuota returns for a quota.
func (s *Store) SeedServiceQuota(serviceCode, quotaCode string, value float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serviceQuotas[quotaKey(serviceCode, quotaCode)] = value
}

// GetServiceQuota returns a seeded quota, or NoSuchResourceException for a
// quota that was never seeded.
func (f *FakeServiceQuotas) GetServiceQuota(ctx context.Context, params *servicequotas.GetServiceQuotaInput, optFns ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("GetServiceQuota", params)
	if err := f.store.failure("GetServiceQuota"); err != nil {
		return nil, err
	}
	key := quotaKey(aws.ToString(params.ServiceCode), aws.ToString(params.QuotaCode))
	value, ok := f.store.serviceQuotas[key]
	if !ok {
		return nil, &sqtypes.NoSuchResourceException{
			Message: aws.String(fmt.Sprintf("The service quota %s does not exist.", key)),
		}
	}
	return &servicequotas.GetServiceQuotaOutput{Quota: &sqtypes.ServiceQuota{
		ServiceCode: params.ServiceCode,
		QuotaCode:   params.QuotaCode,
		Value:       aws.Float64(value),
	}}, nil
}
