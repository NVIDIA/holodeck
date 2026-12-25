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
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// TestCreateSetsMetadataAndRootVolumeOptions runs Create and checks the
// instance metadata and root volume options of every RunInstances request it
// sent, with and without a root volume size in the environment.
func TestCreateSetsMetadataAndRootVolumeOptions(t *testing.T) {
	const (
		imageID    = "ami-options-test"
		rootDevice = "/dev/xvdr"
	)
	image := v1alpha1.Image{ImageId: aws.String(imageID), Architecture: "x86_64"}

	single := func(size *int32) v1alpha1.Environment {
		env := singleNodeEnv("options-single")
		env.Spec.Image = image
		env.Spec.RootVolumeSizeGB = size
		return env
	}
	ha := func(cpSize, workerSize *int32) v1alpha1.Environment {
		env := haClusterEnv("options-ha")
		env.Spec.Cluster.ControlPlane.Image = &image
		env.Spec.Cluster.ControlPlane.RootVolumeSizeGB = cpSize
		env.Spec.Cluster.Workers.Image = &image
		env.Spec.Cluster.Workers.RootVolumeSizeGB = workerSize
		return env
	}

	// wantSizes maps the Role tag of a request, "" for a single node, to the
	// root volume size of each request with that role.
	tests := []struct {
		name      string
		env       v1alpha1.Environment
		wantSizes map[string][]int32
	}{
		{"single node, default root volume", single(nil), map[string][]int32{"": {64}}},
		{"single node, explicit root volume", single(aws.Int32(128)), map[string][]int32{"": {128}}},
		{"HA cluster, default root volumes", ha(nil, nil),
			map[string][]int32{"control-plane": {64, 64, 64}, "worker": {64}}},
		{"HA cluster, explicit root volumes", ha(aws.Int32(100), aws.Int32(200)),
			map[string][]int32{"control-plane": {100, 100, 100}, "worker": {200}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := awsfake.New()
			f.Store.SeedImage(types.Image{
				ImageId:        aws.String(imageID),
				Architecture:   types.ArchitectureValuesX8664,
				RootDeviceName: aws.String(rootDevice),
				State:          types.ImageStateAvailable,
			})
			createEnv(t, f, tt.env)

			gotSizes := map[string][]int32{}
			for _, input := range f.Store.Inputs("RunInstances") {
				in := input.(*ec2.RunInstancesInput)
				assert.Equal(t, &types.InstanceMetadataOptionsRequest{
					HttpEndpoint:            "enabled",
					HttpTokens:              "required",
					HttpPutResponseHopLimit: aws.Int32(2),
				}, in.MetadataOptions)

				require.Len(t, in.BlockDeviceMappings, 1)
				ebs := in.BlockDeviceMappings[0].Ebs
				require.NotNil(t, ebs)
				require.NotNil(t, ebs.VolumeSize)
				// Without KmsKeyId, EC2 uses the account's default EBS key.
				assert.Equal(t, types.BlockDeviceMapping{
					DeviceName: aws.String(rootDevice),
					Ebs: &types.EbsBlockDevice{
						Encrypted:  aws.Bool(true),
						VolumeSize: ebs.VolumeSize,
						VolumeType: "gp2",
					},
				}, in.BlockDeviceMappings[0])

				role := requestTag(in, "Role")
				gotSizes[role] = append(gotSizes[role], *ebs.VolumeSize)
			}
			assert.Equal(t, tt.wantSizes, gotSizes)
		})
	}
}

// requestTag returns the value of the instance tag key in a RunInstances
// request, or "" when the request does not set it.
func requestTag(in *ec2.RunInstancesInput, key string) string {
	for _, spec := range in.TagSpecifications {
		for _, tag := range spec.Tags {
			if aws.ToString(tag.Key) == key {
				return aws.ToString(tag.Value)
			}
		}
	}
	return ""
}
