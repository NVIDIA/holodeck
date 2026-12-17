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
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// The trust policies of the two roles an eks environment uses.
const (
	eksClusterTrustPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
		`"Principal":{"Service":"eks.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	eksNodeTrustPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
		`"Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
)

// SeedEKSEnvironment stores what a successful eks create leaves behind,
// without recording any API call: an ACTIVE cluster with an ACTIVE node group
// "ng", the cluster and node roles under /holodeck/ with their managed
// policies and tags, a 10.0.0.0/16 VPC, subnets in <region>a and <region>b,
// an attached internet gateway, and a route table associated with both
// subnets. It returns the status.eks that names every resource. The cluster
// takes a seeded SeedNextClusterEndpoint, like a created one. Every resource
// carries Name=cluster, as when the environment is named after its cluster.
func (f *Fake) SeedEKSEnvironment(region, cluster string) v1alpha1.EKSStatus {
	return f.SeedEKSEnvironmentNamed(region, cluster, cluster)
}

// SeedEKSEnvironmentNamed is SeedEKSEnvironment for an environment called
// envName whose cluster is called cluster: every resource carries
// Name=envName, as when the CLI names the cluster after the instance ID.
func (f *Fake) SeedEKSEnvironmentNamed(region, cluster, envName string) v1alpha1.EKSStatus {
	s := f.Store
	s.mu.Lock()
	defer s.mu.Unlock()

	std := internalaws.StandardTags(envName)
	ec2Tags := make([]ec2types.Tag, 0, len(std))
	tagMap := make(map[string]string, len(std))
	for _, t := range std {
		ec2Tags = append(ec2Tags, ec2types.Tag{Key: aws.String(t.Key), Value: aws.String(t.Value)})
		tagMap[t.Key] = t.Value
	}

	vpcID := s.nextID("vpc")
	s.Vpcs[vpcID] = &ec2types.Vpc{
		VpcId:     aws.String(vpcID),
		CidrBlock: aws.String("10.0.0.0/16"),
		State:     ec2types.VpcStateAvailable,
		Tags:      ec2Tags,
	}

	var subnetIDs []string
	for _, sn := range []struct{ cidr, zone string }{
		{"10.0.0.0/19", region + "a"},
		{"10.0.32.0/19", region + "b"},
	} {
		id := s.nextID("subnet")
		s.Subnets[id] = &ec2types.Subnet{
			SubnetId:            aws.String(id),
			VpcId:               aws.String(vpcID),
			CidrBlock:           aws.String(sn.cidr),
			AvailabilityZone:    aws.String(sn.zone),
			MapPublicIpOnLaunch: aws.Bool(true),
			State:               ec2types.SubnetStateAvailable,
			Tags:                ec2Tags,
		}
		subnetIDs = append(subnetIDs, id)
	}

	igwID := s.nextID("igw")
	s.InternetGateways[igwID] = &ec2types.InternetGateway{
		InternetGatewayId: aws.String(igwID),
		Attachments:       []ec2types.InternetGatewayAttachment{{State: ec2types.AttachmentStatusAttached, VpcId: aws.String(vpcID)}},
		Tags:              ec2Tags,
	}

	rtID := s.nextID("rtb")
	rt := &ec2types.RouteTable{
		RouteTableId: aws.String(rtID),
		VpcId:        aws.String(vpcID),
		Routes:       []ec2types.Route{{DestinationCidrBlock: aws.String("0.0.0.0/0"), GatewayId: aws.String(igwID)}},
		Tags:         ec2Tags,
	}
	for _, subnetID := range subnetIDs {
		rt.Associations = append(rt.Associations, ec2types.RouteTableAssociation{
			RouteTableAssociationId: aws.String(s.nextID("rtbassoc")),
			RouteTableId:            aws.String(rtID),
			SubnetId:                aws.String(subnetID),
			Main:                    aws.Bool(false),
		})
	}
	s.RouteTables[rtID] = rt

	// The role tags go through internalaws.IAMTagValue, as the eks
	// provider's create writes them.
	roleTags := make([]iamtypes.Tag, 0, len(std)+2)
	for _, t := range std {
		roleTags = append(roleTags, iamtypes.Tag{Key: aws.String(t.Key), Value: aws.String(internalaws.IAMTagValue(t.Value))})
	}
	roleTags = append(roleTags,
		iamtypes.Tag{Key: aws.String("holodeck.nvidia.com/cluster"), Value: aws.String(internalaws.IAMTagValue(cluster))},
		iamtypes.Tag{Key: aws.String("holodeck.nvidia.com/region"), Value: aws.String(internalaws.IAMTagValue(region))},
	)
	clusterRole := s.putRole(cluster+"-eks-cluster", "/holodeck/", eksClusterTrustPolicy, roleTags)
	s.AttachedPolicies[cluster+"-eks-cluster"] = []string{"arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"}
	nodeRole := s.putRole(cluster+"-eks-node", "/holodeck/", eksNodeTrustPolicy, slices.Clone(roleTags))
	s.AttachedPolicies[cluster+"-eks-node"] = []string{
		"arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
		"arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
		"arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly",
	}

	ep := s.takeClusterEndpoint(cluster)
	c := &ekstypes.Cluster{
		Name:    aws.String(cluster),
		Arn:     aws.String(clusterARN(region, cluster)),
		Version: aws.String(defaultKubernetesVersion),
		RoleArn: clusterRole.Arn,
		ResourcesVpcConfig: &ekstypes.VpcConfigResponse{
			VpcId:                 aws.String(vpcID),
			SubnetIds:             subnetIDs,
			EndpointPublicAccess:  true,
			EndpointPrivateAccess: true,
		},
		AccessConfig: &ekstypes.AccessConfigResponse{
			AuthenticationMode:                      ekstypes.AuthenticationModeApiAndConfigMap,
			BootstrapClusterCreatorAdminPermissions: aws.Bool(true),
		},
		Tags:      tagMap,
		CreatedAt: aws.Time(s.now()),
	}
	s.activateCluster(c, ep)
	s.Clusters[cluster] = c

	s.Nodegroups[nodegroupKey(cluster, "ng")] = &ekstypes.Nodegroup{
		ClusterName:   aws.String(cluster),
		NodegroupName: aws.String("ng"),
		NodegroupArn:  aws.String(fmt.Sprintf("arn:aws:eks:%s:%s:nodegroup/%s/ng/%s", region, fakeAccount, cluster, s.nextID("ng"))),
		Status:        ekstypes.NodegroupStatusActive,
		NodeRole:      nodeRole.Arn,
		Subnets:       subnetIDs,
		InstanceTypes: []string{"t3.medium"},
		AmiType:       ekstypes.AMITypesAl2023X8664Standard,
		ScalingConfig: &ekstypes.NodegroupScalingConfig{MinSize: aws.Int32(1), MaxSize: aws.Int32(1), DesiredSize: aws.Int32(1)},
		Version:       aws.String(defaultKubernetesVersion),
		Tags:          tagMap,
		CreatedAt:     aws.Time(s.now()),
	}

	return v1alpha1.EKSStatus{
		Region:            region,
		ClusterName:       cluster,
		ClusterARN:        aws.ToString(c.Arn),
		Endpoint:          ep.endpoint,
		KubernetesVersion: defaultKubernetesVersion,
		NodeGroups:        []string{"ng"},
		ClusterRoleName:   cluster + "-eks-cluster",
		NodeRoleName:      cluster + "-eks-node",
		VpcID:             vpcID,
		SubnetIDs:         append([]string(nil), subnetIDs...),
		InternetGatewayID: igwID,
		RouteTableID:      rtID,
	}
}
