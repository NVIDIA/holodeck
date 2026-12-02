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

package cleanup_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cli "github.com/urfave/cli/v3"

	"github.com/NVIDIA/holodeck/cmd/cli/cleanup"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	pkgcleanup "github.com/NVIDIA/holodeck/pkg/cleanup"
)

// deadlineEKS is the fake EKS client except that ListClusters, the first call
// the cleanup of a VPC makes, records the deadline of its context.
type deadlineEKS struct {
	*awsfake.FakeEKS
	deadlines *[]time.Time
}

func (d deadlineEKS) ListClusters(ctx context.Context, in *eks.ListClustersInput,
	opts ...func(*eks.Options)) (*eks.ListClustersOutput, error) {
	if deadline, ok := ctx.Deadline(); ok {
		*d.deadlines = append(*d.deadlines, deadline)
	}
	return d.FakeEKS.ListClusters(ctx, in, opts...)
}

// TestCleanupPerVPCTimeout: the cleanup of each VPC runs under a deadline of
// --timeout after it starts, 75m by default. The EKS teardown that cleanup
// runs for a VPC that holds a cluster takes up to 73.5m when every wait runs
// to its bound (30m for the node groups, 30m for the cluster, 10m for the
// network interfaces, 1.5m of VPC delete retries, 2m for the rest), so a
// shorter default cuts it short and leaves the cluster DELETING and the VPC
// in place.
// Mutation: restore the 15m default -> the default row's deadline is 15m
// after the start -> RED.
func TestCleanupPerVPCTimeout(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		flags []string
		want  time.Duration
	}{
		{name: "default", want: 75 * time.Minute},
		{name: "--timeout", flags: []string{"--timeout", "20m"}, want: 20 * time.Minute},
		{name: "-t", flags: []string{"-t", "2h"}, want: 2 * time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := awsfake.New()
			out, err := f.EC2.CreateVpc(t.Context(), &ec2.CreateVpcInput{CidrBlock: aws.String("10.0.0.0/16")})
			require.NoError(t, err)
			vpcID := aws.ToString(out.Vpc.VpcId)
			var deadlines []time.Time
			log := logger.NewLogger()
			log.Out = io.Discard
			app := &cli.Command{Commands: []*cli.Command{cleanup.NewCommand(log,
				pkgcleanup.WithEC2Client(f.EC2),
				pkgcleanup.WithELBv2Client(f.ELBv2),
				pkgcleanup.WithEKSClient(deadlineEKS{FakeEKS: f.EKS, deadlines: &deadlines}),
				pkgcleanup.WithIAMClient(f.IAM),
				pkgcleanup.WithELBClient(f.ELB),
			)}}
			args := append([]string{"holodeck", "cleanup", "--force", "--region", "us-west-2"}, tc.flags...)

			start := time.Now()
			require.NoError(t, app.Run(t.Context(), append(args, vpcID)))
			end := time.Now()

			require.Len(t, deadlines, 1)
			assert.WithinRange(t, deadlines[0], start.Add(tc.want), end.Add(tc.want))
			assert.NotContains(t, f.Store.Vpcs, vpcID)
		})
	}
}
