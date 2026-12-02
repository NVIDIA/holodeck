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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	sqtypes "github.com/aws/aws-sdk-go-v2/service/servicequotas/types"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// dryRunFailed is how every failed DryRun starts; each failure follows on
// its own "\n- " line.
const dryRunFailed = "dryrun failed for eks environment test-eks:"

// quotaAnswer is what quotaOverride answers for one quota code.
type quotaAnswer struct {
	out *servicequotas.GetServiceQuotaOutput
	err error
}

// quotaOverride is the fake Service Quotas client, except for the quota
// codes in answers, which get that output and error instead.
type quotaOverride struct {
	*awsfake.FakeServiceQuotas
	answers map[string]quotaAnswer
}

func (q quotaOverride) GetServiceQuota(ctx context.Context, in *servicequotas.GetServiceQuotaInput, optFns ...func(*servicequotas.Options)) (*servicequotas.GetServiceQuotaOutput, error) {
	if a, ok := q.answers[aws.ToString(in.QuotaCode)]; ok {
		return a.out, a.err
	}
	return q.FakeServiceQuotas.GetServiceQuota(ctx, in, optFns...)
}

// quotaInputs returns each GetServiceQuota input as {service, quota code}.
func quotaInputs(t *testing.T, f *awsfake.Fake) [][2]string {
	t.Helper()
	var out [][2]string
	for _, in := range inputs[*servicequotas.GetServiceQuotaInput](t, f, "GetServiceQuota") {
		out = append(out, [2]string{aws.ToString(in.ServiceCode), aws.ToString(in.QuotaCode)})
	}
	return out
}

// createVPCs creates n VPCs in the fake, as other environments in the
// region would have.
func createVPCs(t *testing.T, f *awsfake.Fake, n int) {
	t.Helper()
	for range n {
		_, err := f.EC2.CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.1.0.0/16")})
		require.NoError(t, err)
	}
}

// TestDryRunPasses: an environment that fits passes, reads only the
// quotas its node groups need, and creates nothing: every call it makes is
// one of the five read-only ones, the fake holds the same resources
// afterwards and no cache file is written.
// Mutations: query the P quota for G types -> the quota inputs RED; demand
// two free VPCs (quota - used < 2 fails) -> the four-VPCs row RED; refuse a
// need equal to the quota (need >= quota) -> the equal-need row RED; write
// the cache -> the cache assertion RED.
func TestDryRunPasses(t *testing.T) {
	cases := []struct {
		name string
		seed func(t *testing.T, f *awsfake.Fake)
	}{
		{name: "default quotas", seed: func(*testing.T, *awsfake.Fake) {}},
		{name: "four of five VPCs in use leaves one", seed: func(t *testing.T, f *awsfake.Fake) { createVPCs(t, f, 4) }},
		{name: "a G and VT need equal to the quota fits", seed: func(_ *testing.T, f *awsfake.Fake) {
			f.Store.SeedServiceQuota("ec2", "L-DB2E81BA", 4)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			tc.seed(t, f)
			p, cache := newTestProvider(t, twoGroupEnv(), f)
			before := len(f.Store.CallLog())
			countsBefore := f.Store.ResourceCounts()

			require.NoError(t, p.DryRun())

			require.Equal(t, [][2]string{{"vpc", "L-F678F1CE"}, {"ec2", "L-DB2E81BA"}}, quotaInputs(t, f))
			called := slices.Compact(slices.Sorted(slices.Values(f.Store.CallLog()[before:])))
			require.Equal(t, []string{
				"DescribeAvailabilityZones", "DescribeInstanceTypeOfferings", "DescribeInstanceTypes",
				"DescribeVpcs", "GetServiceQuota",
			}, called)
			require.Equal(t, countsBefore, f.Store.ResourceCounts())
			_, err := os.Stat(cache)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// TestDryRunReportsEveryFailure: every check runs, and each failure gets
// its own line, in check order. The zone offerings are not checked when the
// region check failed, nor the vCPU needs when the instance types were not
// described.
// Mutations, each a return at the first failure: at the zone check -> the
// first row has only the zones line -> RED; at the region check
// (failures = append(failures, regionErr) -> return
// p.dryRunFailed([]error{regionErr})) -> the one-zone row has only the
// region line -> RED; at the instance types check (return
// p.dryRunFailed(append(failures, typesErr))) -> the instance types row
// loses its VPC line -> RED.
func TestDryRunReportsEveryFailure(t *testing.T) {
	injected := errors.New("injected")
	cases := []struct {
		name    string
		seed    func(t *testing.T, f *awsfake.Fake)
		wantErr string
	}{
		{
			name: "zone offerings, VPCs and G and VT vCPUs",
			seed: func(t *testing.T, f *awsfake.Fake) {
				f.Store.SeedServiceQuota("ec2", "L-DB2E81BA", 0)
				createVPCs(t, f, 5)
				f.Store.SeedInstanceTypeZones("g4dn.xlarge", "us-west-2a")
			},
			wantErr: dryRunFailed +
				"\n- no two availability zones in us-west-2 offer every requested instance type (t3.medium, g4dn.xlarge)" +
				"\n- VPC quota L-F678F1CE (VPCs per Region) in us-west-2: 5 of 5 in use" +
				"\n- vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 0; node groups gpu need 4",
		},
		{
			name: "one available zone and G and VT vCPUs",
			seed: func(_ *testing.T, f *awsfake.Fake) {
				for _, zone := range []string{"us-west-2b", "us-west-2c", "us-west-2d"} {
					f.Store.SeedAvailabilityZoneState(zone, ec2types.AvailabilityZoneStateUnavailable)
				}
				f.Store.SeedServiceQuota("ec2", "L-DB2E81BA", 0)
			},
			wantErr: dryRunFailed +
				"\n- region us-west-2: EKS needs at least 2 available availability zones, found 1 (us-west-2a)" +
				"\n- vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 0; node groups gpu need 4",
		},
		{
			name: "instance types not described and VPCs",
			seed: func(t *testing.T, f *awsfake.Fake) {
				f.Store.FailNext("DescribeInstanceTypes", injected)
				createVPCs(t, f, 5)
			},
			wantErr: dryRunFailed +
				"\n- describe instance types: injected" +
				"\n- VPC quota L-F678F1CE (VPCs per Region) in us-west-2: 5 of 5 in use",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := awsfake.New()
			tc.seed(t, f)
			p, cache := newTestProvider(t, twoGroupEnv(), f)

			require.EqualError(t, p.DryRun(), tc.wantErr)
			_, err := os.Stat(cache)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

// TestDryRunRejectsAMIProblems: the AMI type rules of Create (Task 6, same
// messages) fail DryRun, and the other checks still run.
// Mutations: skip resolveAMITypes -> every row loses its AMI line -> RED;
// count every g type in G and VT, not only NVIDIA ones -> the last row's
// line says "node groups amd, nv need 8" -> RED.
func TestDryRunRejectsAMIProblems(t *testing.T) {
	cases := []struct {
		name    string
		groups  []v1alpha1.EKSNodeGroupSpec
		seed    func(f *awsfake.Fake)
		wantErr string
	}{
		{
			// g4ad is retired in us-east-1 and us-west-2; g4ad.xlarge is a
			// fixture the fake seeds with an AMD GPU.
			name:    "AMD GPUs",
			groups:  []v1alpha1.EKSNodeGroupSpec{{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1}},
			wantErr: dryRunFailed + "\n- " + amdRefused,
		},
		{
			name: "an arm64 amiType on an x86_64 type",
			groups: []v1alpha1.EKSNodeGroupSpec{
				{Name: "cpu", InstanceType: "t3.medium", Count: 1, AMIType: v1alpha1.EKSAMIAL2023ARM64Standard},
			},
			wantErr: dryRunFailed +
				"\n- node group cpu: amiType AL2023_ARM_64_STANDARD does not match instance type t3.medium (x86_64)",
		},
		{
			// The AMD group is refused and does not count toward the G
			// and VT quota; the NVIDIA one does.
			name: "AMD GPUs and an NVIDIA group over the G and VT quota",
			groups: []v1alpha1.EKSNodeGroupSpec{
				{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1},
				{Name: "nv", InstanceType: "g4dn.xlarge", Count: 1},
			},
			seed: func(f *awsfake.Fake) { f.Store.SeedServiceQuota("ec2", "L-DB2E81BA", 0) },
			wantErr: dryRunFailed + "\n- " + amdRefused +
				"\n- vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 0; node groups nv need 4",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.ValidEKSEnvironment()
			env.Spec.EKS.NodeGroups = tc.groups
			f := awsfake.New()
			if tc.seed != nil {
				tc.seed(f)
			}
			p, _ := newTestProvider(t, env, f)

			require.EqualError(t, p.DryRun(), tc.wantErr)
		})
	}
}

// TestDryRunQuotaBuckets: node groups on NVIDIA types count toward the G
// and VT quota (g types) or the P quota (p types) whatever their AMI type,
// DefaultVCpus times count, summed per quota.
// Mutations: skip NVIDIA types with a STANDARD AMI -> the first row needs
// only 4 -> RED; count each group once, not count times -> the first row
// needs 8 -> RED; put p types in the G and VT quota -> the second row
// names L-DB2E81BA -> RED.
func TestDryRunQuotaBuckets(t *testing.T) {
	cases := []struct {
		name    string
		groups  []v1alpha1.EKSNodeGroupSpec
		seed    func(f *awsfake.Fake)
		wantErr string
	}{
		{
			name: "G and VT, one group with a STANDARD AMI",
			groups: []v1alpha1.EKSNodeGroupSpec{
				{Name: "gpu-a", InstanceType: "g4dn.xlarge", Count: 1},
				{Name: "gpu-b", InstanceType: "g4dn.xlarge", Count: 2, AMIType: v1alpha1.EKSAMIAL2023X8664Standard},
			},
			seed: func(f *awsfake.Fake) { f.Store.SeedServiceQuota("ec2", "L-DB2E81BA", 8) },
			wantErr: dryRunFailed +
				"\n- vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 8; node groups gpu-a, gpu-b need 12",
		},
		{
			// p4d.24xlarge is NVIDIA with 96 default vCPUs (real AWS,
			// 2026-12-02); the fake's catalog does not list it, so it is
			// seeded here.
			name:   "P",
			groups: []v1alpha1.EKSNodeGroupSpec{{Name: "train", InstanceType: "p4d.24xlarge", Count: 1}},
			seed: func(f *awsfake.Fake) {
				f.Store.SeedInstanceType("p4d.24xlarge")
				f.Store.SeedInstanceTypeGPU("p4d.24xlarge", "NVIDIA", 8, 96)
				f.Store.SeedServiceQuota("ec2", "L-417A185B", 0)
			},
			wantErr: dryRunFailed +
				"\n- vCPU quota L-417A185B (Running On-Demand P instances) in us-west-2 is 0; node groups train need 96",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.ValidEKSEnvironment()
			env.Spec.EKS.NodeGroups = tc.groups
			f := awsfake.New()
			tc.seed(f)
			p, _ := newTestProvider(t, env, f)

			require.EqualError(t, p.DryRun(), tc.wantErr)
		})
	}
}

// TestDryRunRegionAndQuotaErrors: a failure of any AWS call DryRun makes is
// reported as its check's line. Each row fails one check and the others
// pass; TestDryRunReportsEveryFailure pins that the others still run. The
// environment needs every call: a CPU, a G and a P group, each within the
// fake's default quotas.
// Mutations: ignore the AZ error -> the first row passes -> RED; check the
// zone offerings when the region check failed -> the one-zone row gains a
// zones line -> RED; drop the region check's zone-type filter (count a
// Local Zone toward the two) -> the Local Zone row gets a zones line, not
// the region line -> RED; ignore any other call's error -> its row RED.
func TestDryRunRegionAndQuotaErrors(t *testing.T) {
	injected := errors.New("injected")
	cases := []struct {
		name    string
		seed    func(f *awsfake.Fake)
		quotas  map[string]quotaAnswer
		wantErr string
	}{
		{
			name:    "DescribeAvailabilityZones in the region check",
			seed:    func(f *awsfake.Fake) { f.Store.FailNext("DescribeAvailabilityZones", injected) },
			wantErr: dryRunFailed + "\n- region us-west-2: describe availability zones: injected",
		},
		{
			name: "fewer than two available zones",
			seed: func(f *awsfake.Fake) {
				for _, zone := range []string{"us-west-2b", "us-west-2c", "us-west-2d"} {
					f.Store.SeedAvailabilityZoneState(zone, ec2types.AvailabilityZoneStateUnavailable)
				}
			},
			wantErr: dryRunFailed +
				"\n- region us-west-2: EKS needs at least 2 available availability zones, found 1 (us-west-2a)",
		},
		{
			// A Local Zone can be available, but selectZones considers
			// only zone type "availability-zone", so it does not count
			// toward the two.
			name: "fewer than two available zones, with an available Local Zone",
			seed: func(f *awsfake.Fake) {
				f.Store.SeedAvailabilityZone(ec2types.AvailabilityZone{
					ZoneName:   aws.String("us-west-2-lax-1a"),
					ZoneType:   aws.String("local-zone"),
					State:      ec2types.AvailabilityZoneStateAvailable,
					RegionName: aws.String("us-west-2"),
				})
				for _, zone := range []string{"us-west-2b", "us-west-2c", "us-west-2d"} {
					f.Store.SeedAvailabilityZoneState(zone, ec2types.AvailabilityZoneStateUnavailable)
				}
			},
			wantErr: dryRunFailed +
				"\n- region us-west-2: EKS needs at least 2 available availability zones, found 1 (us-west-2a)",
		},
		{
			name: "DescribeInstanceTypes for the vCPU counts",
			seed: func(f *awsfake.Fake) { f.Store.FailNext("DescribeInstanceTypes", injected) },
			// Without the types, neither the AMI types nor the vCPU needs
			// are known, so the one line covers both.
			wantErr: dryRunFailed + "\n- describe instance types: injected",
		},
		{
			name: "DescribeInstanceTypes in resolveAMITypes",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeInstanceTypes", nil)
				f.Store.FailNext("DescribeInstanceTypes", injected)
			},
			wantErr: dryRunFailed + "\n- describe instance types: injected",
		},
		{
			name: "DescribeAvailabilityZones in the zone check",
			seed: func(f *awsfake.Fake) {
				f.Store.FailNext("DescribeAvailabilityZones", nil)
				f.Store.FailNext("DescribeAvailabilityZones", injected)
			},
			wantErr: dryRunFailed + "\n- describe availability zones: injected",
		},
		{
			name:    "DescribeInstanceTypeOfferings",
			seed:    func(f *awsfake.Fake) { f.Store.FailNext("DescribeInstanceTypeOfferings", injected) },
			wantErr: dryRunFailed + "\n- describe instance type offerings: injected",
		},
		{
			name:    "DescribeVpcs",
			seed:    func(f *awsfake.Fake) { f.Store.FailNext("DescribeVpcs", injected) },
			wantErr: dryRunFailed + "\n- VPC quota L-F678F1CE (VPCs per Region) in us-west-2: describe vpcs: injected",
		},
		{
			name:    "GetServiceQuota for VPCs",
			quotas:  map[string]quotaAnswer{"L-F678F1CE": {err: injected}},
			wantErr: dryRunFailed + "\n- read quota L-F678F1CE in us-west-2: injected",
		},
		{
			name: "GetServiceQuota for G and VT, a quota the service does not have",
			quotas: map[string]quotaAnswer{"L-DB2E81BA": {err: &sqtypes.NoSuchResourceException{
				Message: aws.String("The service quota ec2/L-DB2E81BA does not exist."),
			}}},
			wantErr: dryRunFailed + "\n- read quota L-DB2E81BA in us-west-2: " +
				"NoSuchResourceException: The service quota ec2/L-DB2E81BA does not exist.",
		},
		{
			name:    "GetServiceQuota for P",
			quotas:  map[string]quotaAnswer{"L-417A185B": {err: injected}},
			wantErr: dryRunFailed + "\n- read quota L-417A185B in us-west-2: injected",
		},
		{
			name:    "GetServiceQuota without a value",
			quotas:  map[string]quotaAnswer{"L-F678F1CE": {out: &servicequotas.GetServiceQuotaOutput{}}},
			wantErr: dryRunFailed + "\n- read quota L-F678F1CE in us-west-2: the response carries no quota value",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testutil.ValidEKSEnvironment()
			env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{
				{Name: "cpu", InstanceType: "t3.medium", Count: 1},
				{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1},
				{Name: "train", InstanceType: "p4d.24xlarge", Count: 1},
			}
			f := awsfake.New()
			f.Store.SeedInstanceTypeGPU("p4d.24xlarge", "NVIDIA", 8, 96)
			if tc.seed != nil {
				tc.seed(f)
			}
			var opts []Option
			if tc.quotas != nil {
				opts = append(opts, WithServiceQuotasClient(quotaOverride{FakeServiceQuotas: f.ServiceQuotas, answers: tc.quotas}))
			}
			p, _ := newTestProvider(t, env, f, opts...)

			require.EqualError(t, p.DryRun(), tc.wantErr)
		})
	}
}

// TestDryRunWithoutAWSConfig: when the AWS config does not load, DryRun
// reports it as its one failure. Mutation: ignore the ensureClients error
// -> nil clients -> panic -> RED.
func TestDryRunWithoutAWSConfig(t *testing.T) {
	t.Setenv("AWS_PROFILE", "holodeck-missing-profile")
	cache := filepath.Join(t.TempDir(), "cache.yaml")
	p, err := New(testLogger(), *testutil.ValidEKSEnvironment(), cache)
	require.NoError(t, err)

	require.EqualError(t, p.DryRun(), dryRunFailed+
		"\n- load aws config for region us-west-2: failed to get shared config profile, holodeck-missing-profile")
	_, err = os.Stat(cache)
	require.ErrorIs(t, err, os.ErrNotExist)
}

// TestDryRunReportsEveryCheck pins that each check still runs, and its failure is
// still reported, after an earlier check failed. Mutations that turn it RED:
// return at the first vCPU quota that is exceeded (the "G and P both over quota"
// row) or that cannot be read (the "G quota unreadable" row); skip the zone
// offerings when DescribeInstanceTypes fails (the "instance types not described"
// row); drop the VPC failure when the region check failed (the "one available
// zone and VPCs" row); drop the AMI failure when the region check failed (the
// "one available zone and AMD GPUs" row).
func TestDryRunReportsEveryCheck(t *testing.T) {
	injected := errors.New("injected")
	gp := []v1alpha1.EKSNodeGroupSpec{
		{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1},
		{Name: "train", InstanceType: "p4d.24xlarge", Count: 1},
	}
	cases := []struct {
		name    string
		groups  []v1alpha1.EKSNodeGroupSpec
		seed    func(t *testing.T, f *awsfake.Fake)
		quotas  map[string]quotaAnswer
		wantErr string
	}{
		{
			name:   "G and P both over quota",
			groups: gp,
			seed: func(_ *testing.T, f *awsfake.Fake) {
				f.Store.SeedInstanceTypeGPU("p4d.24xlarge", "NVIDIA", 8, 96)
				f.Store.SeedServiceQuota("ec2", "L-DB2E81BA", 0)
				f.Store.SeedServiceQuota("ec2", "L-417A185B", 0)
			},
			wantErr: dryRunFailed +
				"\n- vCPU quota L-DB2E81BA (Running On-Demand G and VT instances) in us-west-2 is 0; node groups gpu need 4" +
				"\n- vCPU quota L-417A185B (Running On-Demand P instances) in us-west-2 is 0; node groups train need 96",
		},
		{
			name:   "G quota unreadable and P over quota",
			groups: gp,
			seed: func(_ *testing.T, f *awsfake.Fake) {
				f.Store.SeedInstanceTypeGPU("p4d.24xlarge", "NVIDIA", 8, 96)
				f.Store.SeedServiceQuota("ec2", "L-417A185B", 0)
			},
			quotas: map[string]quotaAnswer{"L-DB2E81BA": {err: injected}},
			wantErr: dryRunFailed +
				"\n- read quota L-DB2E81BA in us-west-2: injected" +
				"\n- vCPU quota L-417A185B (Running On-Demand P instances) in us-west-2 is 0; node groups train need 96",
		},
		{
			name: "instance types not described and zone offerings",
			seed: func(_ *testing.T, f *awsfake.Fake) {
				f.Store.FailNext("DescribeInstanceTypes", injected)
				f.Store.SeedInstanceTypeZones("g4dn.xlarge", "us-west-2a")
			},
			wantErr: dryRunFailed +
				"\n- describe instance types: injected" +
				"\n- no two availability zones in us-west-2 offer every requested instance type (t3.medium, g4dn.xlarge)",
		},
		{
			name: "one available zone and VPCs",
			seed: func(t *testing.T, f *awsfake.Fake) {
				for _, zone := range []string{"us-west-2b", "us-west-2c", "us-west-2d"} {
					f.Store.SeedAvailabilityZoneState(zone, ec2types.AvailabilityZoneStateUnavailable)
				}
				createVPCs(t, f, 5)
			},
			wantErr: dryRunFailed +
				"\n- region us-west-2: EKS needs at least 2 available availability zones, found 1 (us-west-2a)" +
				"\n- VPC quota L-F678F1CE (VPCs per Region) in us-west-2: 5 of 5 in use",
		},
		{
			name:   "one available zone and AMD GPUs",
			groups: []v1alpha1.EKSNodeGroupSpec{{Name: "amd", InstanceType: "g4ad.xlarge", Count: 1}},
			seed: func(_ *testing.T, f *awsfake.Fake) {
				for _, zone := range []string{"us-west-2b", "us-west-2c", "us-west-2d"} {
					f.Store.SeedAvailabilityZoneState(zone, ec2types.AvailabilityZoneStateUnavailable)
				}
			},
			wantErr: dryRunFailed +
				"\n- region us-west-2: EKS needs at least 2 available availability zones, found 1 (us-west-2a)" +
				"\n- " + amdRefused,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := twoGroupEnv()
			if tc.groups != nil {
				e := testutil.ValidEKSEnvironment()
				e.Spec.EKS.NodeGroups = tc.groups
				env = e
			}
			f := awsfake.New()
			tc.seed(t, f)
			var opts []Option
			if tc.quotas != nil {
				opts = append(opts, WithServiceQuotasClient(quotaOverride{FakeServiceQuotas: f.ServiceQuotas, answers: tc.quotas}))
			}
			p, _ := newTestProvider(t, env, f, opts...)

			require.EqualError(t, p.DryRun(), tc.wantErr)
		})
	}
}
