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

	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
)

// ServiceQuotasClient defines the Service Quotas operations holodeck uses to
// check account limits before it creates anything. It enables dependency
// injection so tests can substitute a fake for the real client.
type ServiceQuotasClient interface {
	// GetServiceQuota returns the applied value of one quota.
	GetServiceQuota(ctx context.Context, params *servicequotas.GetServiceQuotaInput,
		optFns ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error)
}

// Ensure *servicequotas.Client implements ServiceQuotasClient at compile time.
var _ ServiceQuotasClient = (*servicequotas.Client)(nil)
