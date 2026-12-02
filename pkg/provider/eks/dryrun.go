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
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
)

// The Service Quotas codes DryRun reads
// (https://docs.aws.amazon.com/vpc/latest/userguide/amazon-vpc-limits.html,
// https://docs.aws.amazon.com/ec2/latest/instancetypes/ec2-instance-quotas.html;
// codes and names checked with get-service-quota in us-west-2 on
// 2026-12-02). The G and VT and the P quotas count vCPUs.
const (
	// QuotaVPCs is "VPCs per Region" (service vpc).
	QuotaVPCs = "L-F678F1CE"
	// QuotaGVT is "Running On-Demand G and VT instances" (service ec2).
	QuotaGVT = "L-DB2E81BA"
	// QuotaP is "Running On-Demand P instances" (service ec2).
	QuotaP = "L-417A185B"

	quotaServiceVPC = "vpc"
	quotaServiceEC2 = "ec2"
	quotaNameVPCs   = "VPCs per Region"
	quotaNameGVT    = "Running On-Demand G and VT instances"
	quotaNameP      = "Running On-Demand P instances"

	// minZones is how many availability zones an EKS cluster needs.
	minZones = 2
)

// DryRun checks, read-only, that the environment can be created in
// spec.eks.region. The checks are: the region has at least two available
// zones; every node group's AMI type resolves (resolveAMITypes); two zones
// offer every instance type (selectZones); the VPC quota has room for one
// more VPC; and for the node groups on NVIDIA types, whatever their AMI
// type, DefaultVCpus times count summed per vCPU quota (g types: G and VT,
// p types: P) is at most the quota. Usage by running instances is not
// subtracted: no API reports it without CloudWatch. Every check runs, and
// the error has one "\n- <failure>" line per failed check. The zone
// offerings are checked only when the region check passed, which already
// names the cause otherwise; the AMI types and vCPU needs only when the
// instance types were described. DryRun writes no cache and creates
// nothing.
func (p *Provider) DryRun() error {
	ctx := context.Background()
	if err := p.ensureClients(ctx); err != nil {
		return p.dryRunFailed([]error{err})
	}

	var failures []error
	regionErr := p.checkRegion(ctx)
	if regionErr != nil {
		failures = append(failures, regionErr)
	}
	infos, typesErr := p.describeTypes(ctx)
	if typesErr != nil {
		failures = append(failures, typesErr)
	} else if _, err := p.resolveAMITypes(ctx); err != nil {
		failures = append(failures, err)
	}
	if regionErr == nil {
		if _, err := p.selectZones(ctx, nil); err != nil {
			failures = append(failures, err)
		}
	}
	if err := p.checkVPCHeadroom(ctx); err != nil {
		failures = append(failures, err)
	}
	if typesErr == nil {
		failures = append(failures, p.checkVCPUQuotas(ctx, infos)...)
	}

	if len(failures) > 0 {
		return p.dryRunFailed(failures)
	}
	p.log.Info("Dry run passed for EKS environment %s in %s", p.clusterName, p.region)
	return nil
}

// dryRunFailed returns "dryrun failed for eks environment <cluster>:" and
// one "\n- <failure>" line per failure, wrapping each.
func (p *Provider) dryRunFailed(failures []error) error {
	format := "dryrun failed for eks environment %s:" + strings.Repeat("\n- %w", len(failures))
	args := make([]any, 0, len(failures)+1)
	args = append(args, p.clusterName)
	for _, f := range failures {
		args = append(args, f)
	}
	return fmt.Errorf(format, args...)
}

// checkRegion fails unless the region has at least minZones available
// standard zones (the zones selectZones considers).
func (p *Provider) checkRegion(ctx context.Context) error {
	out, err := p.ec2.DescribeAvailabilityZones(ctx, &ec2.DescribeAvailabilityZonesInput{
		Filters: []ec2types.Filter{
			{Name: aws.String("zone-type"), Values: []string{"availability-zone"}},
			{Name: aws.String("state"), Values: []string{string(ec2types.AvailabilityZoneStateAvailable)}},
		},
	})
	if err != nil {
		return fmt.Errorf("region %s: describe availability zones: %w", p.region, err)
	}
	zones := make([]string, 0, len(out.AvailabilityZones))
	for _, z := range out.AvailabilityZones {
		zones = append(zones, aws.ToString(z.ZoneName))
	}
	if len(zones) >= minZones {
		return nil
	}
	slices.Sort(zones)
	found := strconv.Itoa(len(zones))
	if len(zones) > 0 {
		found += " (" + strings.Join(zones, ", ") + ")"
	}
	return fmt.Errorf("region %s: EKS needs at least %d available availability zones, found %s",
		p.region, minZones, found)
}

// checkVPCHeadroom fails unless the VPC quota exceeds the number of VPCs in
// the region: the environment needs one VPC of its own.
func (p *Provider) checkVPCHeadroom(ctx context.Context) error {
	quota, err := p.readQuota(ctx, quotaServiceVPC, QuotaVPCs)
	if err != nil {
		return err
	}
	used := 0
	pages := ec2.NewDescribeVpcsPaginator(p.ec2, &ec2.DescribeVpcsInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("VPC quota %s (%s) in %s: describe vpcs: %w", QuotaVPCs, quotaNameVPCs, p.region, err)
		}
		used += len(page.Vpcs)
	}
	if quota-float64(used) < 1 {
		return fmt.Errorf("VPC quota %s (%s) in %s: %d of %s in use",
			QuotaVPCs, quotaNameVPCs, p.region, used, formatQuota(quota))
	}
	return nil
}

// checkVCPUQuotas returns one failure per vCPU quota the node groups on
// NVIDIA types exceed, or cannot read. Each such group adds DefaultVCpus
// times count to the quota of its type's family; a quota no group needs is
// not read.
func (p *Provider) checkVCPUQuotas(ctx context.Context, infos map[string]ec2types.InstanceTypeInfo) []error {
	var failures []error
	for _, q := range []struct{ code, name, prefix string }{
		{code: QuotaGVT, name: quotaNameGVT, prefix: "g"},
		{code: QuotaP, name: quotaNameP, prefix: "p"},
	} {
		var need int64
		var groups []string
		for _, ng := range p.env.Spec.EKS.NodeGroups {
			info := infos[ng.InstanceType]
			if !strings.HasPrefix(ng.InstanceType, q.prefix) || !hasNVIDIAGPU(info) {
				continue
			}
			var vcpus int32
			if info.VCpuInfo != nil {
				vcpus = aws.ToInt32(info.VCpuInfo.DefaultVCpus)
			}
			need += int64(vcpus) * int64(ng.Count)
			groups = append(groups, ng.Name)
		}
		if len(groups) == 0 {
			continue
		}
		quota, err := p.readQuota(ctx, quotaServiceEC2, q.code)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if float64(need) > quota {
			failures = append(failures, fmt.Errorf("vCPU quota %s (%s) in %s is %s; node groups %s need %d",
				q.code, q.name, p.region, formatQuota(quota), strings.Join(groups, ", "), need))
		}
	}
	return failures
}

// hasNVIDIAGPU reports whether the instance type has an NVIDIA GPU: its
// default AMI type, from amiTypeFor, is an NVIDIA one.
func hasNVIDIAGPU(info ec2types.InstanceTypeInfo) bool {
	t, err := amiTypeFor(info)
	return err == nil && isNVIDIAAMI(t)
}

// readQuota returns the applied value of a quota in the provider's region.
func (p *Provider) readQuota(ctx context.Context, service, code string) (float64, error) {
	out, err := p.quotas.GetServiceQuota(ctx, &servicequotas.GetServiceQuotaInput{
		ServiceCode: aws.String(service),
		QuotaCode:   aws.String(code),
	})
	if err != nil {
		return 0, fmt.Errorf("read quota %s in %s: %w", code, p.region, err)
	}
	if out.Quota == nil || out.Quota.Value == nil {
		return 0, fmt.Errorf("read quota %s in %s: the response carries no quota value", code, p.region)
	}
	return *out.Quota.Value, nil
}

// formatQuota formats a quota value without a fraction or an exponent.
func formatQuota(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
