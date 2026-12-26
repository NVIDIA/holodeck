/*
 * Copyright (c) 2023, NVIDIA CORPORATION.  All rights reserved.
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
	"time"

	"github.com/NVIDIA/holodeck/internal/logger"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

const (
	defaultVPCTimeout           = 2 * time.Minute
	defaultSubnetTimeout        = 2 * time.Minute
	defaultIGWTimeout           = 2 * time.Minute
	defaultRouteTableTimeout    = 2 * time.Minute
	defaultSecurityGroupTimeout = 2 * time.Minute
	defaultEC2Timeout           = 10 * time.Minute
	defaultWaiterTimeout        = 15 * time.Minute
	defaultNATGatewayTimeout    = 5 * time.Minute
)

type cleanupFunc func() error

// requireName refuses an environment without metadata.name. Create and
// CreateCluster call it before any request: every resource carries the
// name as its Name tag, and Delete acts only on resources whose Name tag is
// the name the cache file records.
func (p *Provider) requireName() error {
	if p.Environment.Name == "" {
		return fmt.Errorf("create aws environment: the environment has no metadata.name")
	}
	return nil
}

// Create creates an EC2 instance with proper Network configuration
// VPC, Subnet, Internet Gateway, Route Table, Security Group
// If the environment specifies a cluster configuration, it delegates to CreateCluster()
// It refuses an environment without metadata.name before any request
// (requireName).
func (p *Provider) Create() error {
	if err := p.requireName(); err != nil {
		return err
	}

	// Check if this is a multinode cluster deployment
	if p.IsMultinode() {
		return p.CreateCluster()
	}

	// Single-node deployment

	// Validate instance type is available in the region before creating any
	// resources. Without this check, VPC/subnet/IGW/etc. are created and then
	// RunInstances fails with an opaque EC2 "Unsupported configuration" error,
	// leaking resources that must be cleaned up manually.
	if err := p.checkInstanceTypes(); err != nil {
		return fmt.Errorf("pre-flight check failed: %w", err)
	}

	cache := &AWS{AvailabilityZone: p.selectedAvailabilityZone}
	if err := p.recordTarget(cache, "Creating AWS resources"); err != nil {
		return err
	}

	var cleanupStack []cleanupFunc
	var err error

	// Defer cleanup on failure - execute cleanup functions in reverse order
	defer func() {
		if err != nil {
			p.log.Warning("Creation failed, rolling back created resources...")
			for i := len(cleanupStack) - 1; i >= 0; i-- {
				if cleanupErr := cleanupStack[i](); cleanupErr != nil {
					p.log.Warning("Cleanup failed: %v", cleanupErr)
				}
			}
		}
	}()

	if err = p.createVPC(cache); err != nil {
		if updateErr := p.updateDegradedCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Error creating VPC"); updateErr != nil {
			p.log.Warning("Failed to update degraded condition: %v", updateErr)
		}
		return fmt.Errorf("error creating VPC: %w", err)
	}
	cleanupStack = append(cleanupStack, func() error {
		cleanupCache := &AWS{Vpcid: cache.Vpcid}
		return p.deleteVPC(cleanupCache)
	})
	if err = p.updateProgressingCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "VPC created"); err != nil {
		p.log.Warning("Failed to update progressing condition: %v", err)
	}

	if err = p.createSubnet(cache); err != nil {
		if updateErr := p.updateDegradedCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Error creating subnet"); updateErr != nil {
			p.log.Warning("Failed to update degraded condition: %v", updateErr)
		}
		return fmt.Errorf("error creating subnet: %w", err)
	}
	cleanupStack = append(cleanupStack, func() error {
		cleanupCache := &AWS{Subnetid: cache.Subnetid}
		return p.deleteSubnet(cleanupCache)
	})
	if err = p.updateProgressingCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Subnet created"); err != nil {
		p.log.Warning("Failed to update progressing condition: %v", err)
	}

	if err = p.createInternetGateway(cache); err != nil {
		if updateErr := p.updateDegradedCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Error creating Internet Gateway"); updateErr != nil {
			p.log.Warning("Failed to update degraded condition: %v", updateErr)
		}
		return fmt.Errorf("error creating Internet Gateway: %w", err)
	}
	cleanupStack = append(cleanupStack, func() error {
		cleanupCache := &AWS{
			InternetGwid: cache.InternetGwid,
			Vpcid:        cache.Vpcid,
		}
		return p.deleteInternetGateway(cleanupCache)
	})
	if err = p.updateProgressingCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Internet Gateway created"); err != nil {
		p.log.Warning("Failed to update progressing condition: %v", err)
	}

	if err = p.createRouteTable(cache); err != nil {
		if updateErr := p.updateDegradedCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Error creating route table"); updateErr != nil {
			p.log.Warning("Failed to update degraded condition: %v", updateErr)
		}
		return fmt.Errorf("error creating route table: %w", err)
	}
	cleanupStack = append(cleanupStack, func() error {
		cleanupCache := &AWS{
			RouteTable: cache.RouteTable,
			Vpcid:      cache.Vpcid,
		}
		return p.deleteRouteTable(cleanupCache)
	})
	if err = p.updateProgressingCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Route Table created"); err != nil {
		p.log.Warning("Failed to update progressing condition: %v", err)
	}

	if err = p.createSecurityGroup(cache); err != nil {
		if updateErr := p.updateDegradedCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Error creating security group"); updateErr != nil {
			p.log.Warning("Failed to update degraded condition: %v", updateErr)
		}
		return fmt.Errorf("error creating security group: %w", err)
	}
	cleanupStack = append(cleanupStack, func() error {
		// deleteSecurityGroups writes the cache file from the cache it is
		// given, and the later rollback steps do not write it, so it gets
		// every ID and the region and account recordTarget recorded: Delete
		// then removes what the rollback leaves, such as a route table AWS
		// refuses to delete before its subnet, or an instance.
		cleanupCache := *cache
		return p.deleteSecurityGroups(&cleanupCache)
	})
	if err = p.updateProgressingCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Security Group created"); err != nil {
		p.log.Warning("Failed to update progressing condition: %v", err)
	}

	if err = p.createEC2Instance(cache); err != nil {
		if updateErr := p.updateDegradedCondition(*p.DeepCopy(), cache, "v1alpha1.Creating", "Error creating EC2 instance"); updateErr != nil {
			p.log.Warning("Failed to update degraded condition: %v", updateErr)
		}
		return fmt.Errorf("error creating EC2 instance: %w", err)
	}

	// Save objects ID's into a cache file
	if err = p.updateAvailableCondition(*p.Environment, cache); err != nil {
		return fmt.Errorf("error creating cache file: %w", err)
	}
	return nil
}

// createVPC creates a VPC with CIDR
func (p *Provider) createVPC(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating VPC")

	vpcInput := &ec2.CreateVpcInput{
		CidrBlock:                   aws.String("10.0.0.0/16"),
		AmazonProvidedIpv6CidrBlock: &no,
		InstanceTenancy:             types.TenancyDefault,
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeVpc,
				Tags:         p.Tags,
			},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), defaultVPCTimeout)

	defer cancel()

	vpcOutput, err := p.ec2.CreateVpc(ctx, vpcInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating VPC: %w", err)
	}
	cache.Vpcid = *vpcOutput.Vpc.VpcId

	modVcp := &ec2.ModifyVpcAttributeInput{
		VpcId:              vpcOutput.Vpc.VpcId,
		EnableDnsHostnames: &types.AttributeBooleanValue{Value: &yes},
	}

	_, err = p.ec2.ModifyVpcAttribute(context.Background(), modVcp)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error modifying VPC attributes: %w", err)
	}
	cancelLoading(nil)

	return nil
}

// createSubnet creates a subnet for the VPC
func (p *Provider) createSubnet(cache *AWS) error {
	if cache.AvailabilityZone == "" && !p.letAWSChooseAvailabilityZone {
		return fmt.Errorf("no availability zone selected for subnet; the pre-flight must run first")
	}

	cancelLoading := p.log.Loading("Creating subnet")

	subnetInput := &ec2.CreateSubnetInput{
		VpcId:     aws.String(cache.Vpcid),
		CidrBlock: aws.String("10.0.0.0/24"),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeSubnet,
				Tags:         p.Tags,
			},
		},
	}
	if cache.AvailabilityZone != "" {
		subnetInput.AvailabilityZone = aws.String(cache.AvailabilityZone)
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultSubnetTimeout)

	defer cancel()

	subnetOutput, err := p.ec2.CreateSubnet(ctx, subnetInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating subnet: %w", err)
	}
	cache.Subnetid = *subnetOutput.Subnet.SubnetId

	cancelLoading(nil)
	return nil
}

// createInternetGateway creates an Internet Gateway and attaches it to the VPC
func (p *Provider) createInternetGateway(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating Internet Gateway")

	gwInput := &ec2.CreateInternetGatewayInput{
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeInternetGateway,
				Tags:         p.Tags,
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultIGWTimeout)

	defer cancel()

	gwOutput, err := p.ec2.CreateInternetGateway(ctx, gwInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating Internet Gateway: %w", err)
	}
	cache.InternetGwid = *gwOutput.InternetGateway.InternetGatewayId

	// Attach Internet Gateway to the VPC
	attachInput := &ec2.AttachInternetGatewayInput{
		VpcId:             aws.String(cache.Vpcid),
		InternetGatewayId: gwOutput.InternetGateway.InternetGatewayId,
	}
	_, err = p.ec2.AttachInternetGateway(ctx, attachInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error attaching Internet Gateway: %w", err)
	}
	if len(gwOutput.InternetGateway.Attachments) > 0 {
		cache.InternetGatewayAttachment = *gwOutput.InternetGateway.Attachments[0].VpcId
	}

	cancelLoading(nil)
	return nil
}

// createRouteTable creates a route table and associates it with the subnet
func (p *Provider) createRouteTable(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating route table")

	rtInput := &ec2.CreateRouteTableInput{
		VpcId: aws.String(cache.Vpcid),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeRouteTable,
				Tags:         p.Tags,
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultRouteTableTimeout)

	defer cancel()

	rtOutput, err := p.ec2.CreateRouteTable(ctx, rtInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating route table: %w", err)
	}
	cache.RouteTable = *rtOutput.RouteTable.RouteTableId

	// Associate the route table with the subnet
	assocInput := &ec2.AssociateRouteTableInput{
		RouteTableId: rtOutput.RouteTable.RouteTableId,
		SubnetId:     aws.String(cache.Subnetid),
	}
	if _, err = p.ec2.AssociateRouteTable(context.Background(), assocInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error associating route table: %w", err)
	}

	routeInput := &ec2.CreateRouteInput{
		RouteTableId:         rtOutput.RouteTable.RouteTableId,
		DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId:            aws.String(cache.InternetGwid),
	}
	if _, err = p.ec2.CreateRoute(ctx, routeInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating route: %w", err)
	}

	cancelLoading(nil)
	return nil
}

// createSecurityGroup creates a security group to allow external communication
// with K8S control plane and SSH
func (p *Provider) createSecurityGroup(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating security group")

	sgInput := &ec2.CreateSecurityGroupInput{
		GroupName:   &p.ObjectMeta.Name,
		Description: &description,
		VpcId:       aws.String(cache.Vpcid),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeSecurityGroup,
				Tags:         p.Tags,
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultSecurityGroupTimeout)

	defer cancel()

	sgOutput, err := p.ec2.CreateSecurityGroup(ctx, sgInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating security group: %w", err)
	}
	cache.SecurityGroupid = *sgOutput.GroupId

	// Enter the Ingress rules for the security group
	ipRangeMap := make(map[string]bool)
	ipRanges := []types.IpRange{}

	// First lookup for the IP address of the user
	publicIP, err := p.callerIP()
	if err != nil {
		return fmt.Errorf("could not detect public IP for security group (set ingressCidr explicitly): %w", err)
	}
	cidr := publicIP
	p.log.Info("Using detected public IP for security group: %s", cidr)

	// Add the auto-detected IP to the map and list
	ipRangeMap[cidr] = true
	ipRanges = append(ipRanges, types.IpRange{
		CidrIp: &cidr,
	})
	// Then add the IP ranges from the spec, skipping duplicates
	for _, ip := range p.Spec.IngressIpRanges {
		if !ipRangeMap[ip] {
			ipRangeMap[ip] = true
			ipRanges = append(ipRanges, types.IpRange{
				CidrIp: &ip,
			})
		}
	}

	irInput := &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: sgOutput.GroupId,
		IpPermissions: []types.IpPermission{
			{
				FromPort:   aws.Int32(22),
				ToPort:     aws.Int32(22),
				IpProtocol: &tcp,
				IpRanges:   ipRanges,
			},
			{
				FromPort:   &k8s443,
				ToPort:     &k8s443,
				IpProtocol: &tcp,
				IpRanges:   ipRanges,
			},
			{
				FromPort:   &k8s6443,
				ToPort:     &k8s6443,
				IpProtocol: &tcp,
				IpRanges:   ipRanges,
			},
			// Self-referencing: allow all TCP/UDP/ICMP between SG members
			{
				FromPort:         aws.Int32(0),
				ToPort:           aws.Int32(65535),
				IpProtocol:       aws.String("tcp"),
				UserIdGroupPairs: []types.UserIdGroupPair{{GroupId: sgOutput.GroupId}},
			},
			{
				FromPort:         aws.Int32(0),
				ToPort:           aws.Int32(65535),
				IpProtocol:       aws.String("udp"),
				UserIdGroupPairs: []types.UserIdGroupPair{{GroupId: sgOutput.GroupId}},
			},
			{
				FromPort:         aws.Int32(-1),
				ToPort:           aws.Int32(-1),
				IpProtocol:       aws.String("icmp"),
				UserIdGroupPairs: []types.UserIdGroupPair{{GroupId: sgOutput.GroupId}},
			},
		},
	}

	if _, err = p.ec2.AuthorizeSecurityGroupIngress(ctx, irInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error authorizing security group ingress: %w", err)
	}

	cancelLoading(nil)
	return nil
}

// setInstanceOptions sets the root volume and the instance metadata options of
// a RunInstances request, so that they do not depend on account or AMI
// defaults. The root volume is encrypted; without a KmsKeyId, EC2 uses the
// account's default EBS key, or keeps the key of an encrypted AMI the account
// owns. IMDSv2 is required, with a hop limit of 2 because a limit of 1 keeps
// the token response from containers and pods on the instance.
func setInstanceOptions(in *ec2.RunInstancesInput, rootDevice string, volumeSizeGB int32) {
	in.BlockDeviceMappings = []types.BlockDeviceMapping{
		{
			DeviceName: aws.String(rootDevice),
			Ebs: &types.EbsBlockDevice{
				Encrypted:  aws.Bool(true),
				VolumeSize: aws.Int32(volumeSizeGB),
				VolumeType: types.VolumeTypeGp2,
			},
		},
	}
	in.MetadataOptions = &types.InstanceMetadataOptionsRequest{
		HttpEndpoint:            types.InstanceMetadataEndpointStateEnabled,
		HttpTokens:              types.HttpTokensStateRequired,
		HttpPutResponseHopLimit: aws.Int32(2),
	}
}

// createEC2Instance creates an EC2 instance with proper Network configuration
func (p *Provider) createEC2Instance(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating EC2 instance")

	// Check if the image is provided, if not get the latest image
	err := p.setAMI()
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error getting AMI: %w", err)
	}

	// Use a local variable to avoid mutating the package-level storageSizeGB,
	// which would cause a data race if multiple Create() calls run concurrently
	// and pointer aliasing issues with the AWS SDK.
	volumeSize := storageSizeGB
	if p.Spec.RootVolumeSizeGB != nil {
		volumeSize = *p.Spec.RootVolumeSizeGB
	}

	// Query the AMI's root device name — different AMIs use different names
	// (e.g., /dev/sda1 for Ubuntu/Rocky, /dev/xvda for Amazon Linux 2023)
	rootDevice, err := p.describeImageRootDevice(*p.Spec.Image.ImageId)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error getting root device name: %w", err)
	}

	instanceIn := &ec2.RunInstancesInput{
		ImageId:                           p.Spec.Image.ImageId,
		InstanceType:                      types.InstanceType(p.Spec.Type),
		MaxCount:                          &minMaxCount,
		MinCount:                          &minMaxCount,
		InstanceInitiatedShutdownBehavior: types.ShutdownBehaviorTerminate,
		NetworkInterfaces: []types.InstanceNetworkInterfaceSpecification{
			{
				AssociatePublicIpAddress: &yes,
				DeleteOnTermination:      &yes,
				DeviceIndex:              aws.Int32(0),
				Groups: []string{
					cache.SecurityGroupid,
				},
				SubnetId: aws.String(cache.Subnetid),
			},
		},
		KeyName: aws.String(p.Spec.KeyName),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeInstance,
				Tags:         p.Tags,
			},
		},
	}
	setInstanceOptions(instanceIn, rootDevice, volumeSize)
	instanceOut, err := p.ec2.RunInstances(context.Background(), instanceIn)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating instance: %w", err)
	}
	cache.Instanceid = *instanceOut.Instances[0].InstanceId

	waiterOptions := []func(*ec2.InstanceRunningWaiterOptions){
		func(o *ec2.InstanceRunningWaiterOptions) {
			o.MaxDelay = 1 * time.Minute
			o.MinDelay = 5 * time.Second
		},
	}
	waiter := ec2.NewInstanceRunningWaiter(p.ec2, waiterOptions...)

	if err = waiter.Wait(context.Background(), &ec2.DescribeInstancesInput{
		InstanceIds: []string{*instanceOut.Instances[0].InstanceId},
	}, 5*time.Minute, waiterOptions...); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error waiting for instance to be in running state: %w", err)
	}

	// Describe instance now that is running
	instanceRunning, err := p.ec2.DescribeInstances(context.Background(), &ec2.DescribeInstancesInput{
		InstanceIds: []string{*instanceOut.Instances[0].InstanceId},
	})
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error describing instances: %w", err)
	}
	cache.PublicDnsName = *instanceRunning.Reservations[0].Instances[0].PublicDnsName

	// tag network interface
	instance := instanceOut.Instances[0]
	networkInterfaceId := *instance.NetworkInterfaces[0].NetworkInterfaceId
	ctx, cancel := context.WithTimeout(context.Background(), defaultEC2Timeout)

	defer cancel()

	_, err = p.ec2.CreateTags(ctx, &ec2.CreateTagsInput{
		Resources: []string{networkInterfaceId},
		Tags:      p.Tags,
	})
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("fail to tag network to instance: %w", err)
	}

	// Disable Source/Destination Check for Calico networking
	// This is required for Kubernetes CNI plugins (Calico, Flannel, etc.) to work correctly
	// See: https://github.com/NVIDIA/holodeck/issues/586
	_, err = p.ec2.ModifyNetworkInterfaceAttribute(ctx,
		&ec2.ModifyNetworkInterfaceAttributeInput{
			NetworkInterfaceId: aws.String(networkInterfaceId),
			SourceDestCheck: &types.AttributeBooleanValue{
				Value: aws.Bool(false),
			},
		})
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error disabling source/dest check: %w", err)
	}

	cancelLoading(nil)
	return nil
}

// createPublicSubnet creates a public subnet (10.0.1.0/24) for NAT gateway and NLB.
// The subnet is configured with MapPublicIpOnLaunch enabled.
func (p *Provider) createPublicSubnet(cache *AWS) error {
	if cache.AvailabilityZone == "" && !p.letAWSChooseAvailabilityZone {
		return fmt.Errorf("no availability zone selected for public subnet; the pre-flight must run first")
	}

	cancelLoading := p.log.Loading("Creating public subnet")

	// Build tags with a public-specific Name tag
	publicTags := make([]types.Tag, 0, len(p.Tags))
	for _, tag := range p.Tags {
		if tag.Key != nil && *tag.Key == "Name" {
			publicTags = append(publicTags, types.Tag{
				Key:   aws.String("Name"),
				Value: aws.String(*tag.Value + "-public"),
			})
		} else {
			publicTags = append(publicTags, tag)
		}
	}

	subnetInput := &ec2.CreateSubnetInput{
		VpcId:     aws.String(cache.Vpcid),
		CidrBlock: aws.String("10.0.1.0/24"),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeSubnet,
				Tags:         publicTags,
			},
		},
	}
	if cache.AvailabilityZone != "" {
		subnetInput.AvailabilityZone = aws.String(cache.AvailabilityZone)
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultSubnetTimeout)
	defer cancel()

	subnetOutput, err := p.ec2.CreateSubnet(ctx, subnetInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating public subnet: %w", err)
	}
	cache.PublicSubnetid = *subnetOutput.Subnet.SubnetId

	cancelLoading(nil)
	return nil
}

// createNATGateway allocates an EIP and creates a NAT Gateway in the public subnet.
// CRITICAL (D4): If NAT Gateway creation fails, the EIP is released.
func (p *Provider) createNATGateway(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating NAT Gateway")

	ctx, cancel := context.WithTimeout(context.Background(), defaultNATGatewayTimeout)
	defer cancel()

	// Allocate Elastic IP for the NAT Gateway
	eipOutput, err := p.ec2.AllocateAddress(ctx, &ec2.AllocateAddressInput{
		Domain: types.DomainTypeVpc,
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeElasticIp,
				Tags:         p.Tags,
			},
		},
	})
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error allocating EIP for NAT gateway: %w", err)
	}
	cache.EIPAllocationid = *eipOutput.AllocationId

	// Create NAT Gateway in the public subnet
	natOutput, err := p.ec2.CreateNatGateway(ctx, &ec2.CreateNatGatewayInput{
		SubnetId:     aws.String(cache.PublicSubnetid),
		AllocationId: eipOutput.AllocationId,
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeNatgateway,
				Tags:         p.Tags,
			},
		},
	})
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		// D4: Clean up EIP if NAT Gateway creation fails
		p.log.Warning("NAT gateway creation failed, releasing EIP %s", *eipOutput.AllocationId)
		if releaseErr := p.releaseEIP(*eipOutput.AllocationId); releaseErr != nil {
			p.log.Warning("Failed to release EIP %s: %v", *eipOutput.AllocationId, releaseErr)
		}
		cache.EIPAllocationid = ""
		return fmt.Errorf("error creating NAT gateway: %w", err)
	}
	cache.NatGatewayid = *natOutput.NatGateway.NatGatewayId

	// Wait for NAT Gateway to reach "available" state before returning.
	// CreateNatGateway returns immediately with state "pending"; using the
	// NAT GW ID in a CreateRoute call before it is available causes
	// InvalidNatGatewayID.NotFound errors.
	p.log.Info("Waiting for NAT Gateway %s to become available", cache.NatGatewayid)
	for i := 0; i < 60; i++ { // 60 × 5s = 5 minutes max
		p.sleep(5 * time.Second)
		dCtx, dCancel := context.WithTimeout(context.Background(), 30*time.Second)
		out, err := p.ec2.DescribeNatGateways(dCtx, &ec2.DescribeNatGatewaysInput{
			NatGatewayIds: []string{cache.NatGatewayid},
		})
		dCancel()
		if err != nil {
			p.log.Warning("Error checking NAT Gateway state: %v", err)
			continue
		}
		if len(out.NatGateways) > 0 && out.NatGateways[0].State == types.NatGatewayStateAvailable {
			p.log.Info("NAT Gateway %s is available", cache.NatGatewayid)
			cancelLoading(nil)
			return nil
		}
		if len(out.NatGateways) > 0 && out.NatGateways[0].State == types.NatGatewayStateFailed {
			cancelLoading(logger.ErrLoadingFailed)
			return fmt.Errorf("NAT Gateway %s reached failed state", cache.NatGatewayid)
		}
	}

	cancelLoading(logger.ErrLoadingFailed)
	return fmt.Errorf("NAT Gateway %s did not become available within timeout", cache.NatGatewayid)
}

// releaseEIP releases an Elastic IP by allocation ID.
func (p *Provider) releaseEIP(allocationID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), defaultSubnetTimeout)
	defer cancel()

	_, err := p.ec2.ReleaseAddress(ctx, &ec2.ReleaseAddressInput{
		AllocationId: aws.String(allocationID),
	})
	return err
}

// createPublicRouteTable creates a route table for the public subnet with a route to the IGW.
func (p *Provider) createPublicRouteTable(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating public route table")

	rtInput := &ec2.CreateRouteTableInput{
		VpcId: aws.String(cache.Vpcid),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeRouteTable,
				Tags:         p.Tags,
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultRouteTableTimeout)
	defer cancel()

	rtOutput, err := p.ec2.CreateRouteTable(ctx, rtInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating public route table: %w", err)
	}
	cache.PublicRouteTable = *rtOutput.RouteTable.RouteTableId

	// Associate the route table with the public subnet
	assocInput := &ec2.AssociateRouteTableInput{
		RouteTableId: rtOutput.RouteTable.RouteTableId,
		SubnetId:     aws.String(cache.PublicSubnetid),
	}
	if _, err = p.ec2.AssociateRouteTable(ctx, assocInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error associating public route table: %w", err)
	}

	// Route 0.0.0.0/0 to Internet Gateway
	routeInput := &ec2.CreateRouteInput{
		RouteTableId:         rtOutput.RouteTable.RouteTableId,
		DestinationCidrBlock: aws.String("0.0.0.0/0"),
		GatewayId:            aws.String(cache.InternetGwid),
	}
	if _, err = p.ec2.CreateRoute(ctx, routeInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating public route: %w", err)
	}

	cancelLoading(nil)
	return nil
}

// createPrivateRouteTable creates a route table for the private subnet with a route to the NAT GW.
func (p *Provider) createPrivateRouteTable(cache *AWS) error {
	cancelLoading := p.log.Loading("Creating private route table")

	rtInput := &ec2.CreateRouteTableInput{
		VpcId: aws.String(cache.Vpcid),
		TagSpecifications: []types.TagSpecification{
			{
				ResourceType: types.ResourceTypeRouteTable,
				Tags:         p.Tags,
			},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultRouteTableTimeout)
	defer cancel()

	rtOutput, err := p.ec2.CreateRouteTable(ctx, rtInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating private route table: %w", err)
	}
	cache.RouteTable = *rtOutput.RouteTable.RouteTableId

	// Associate the route table with the private subnet
	assocInput := &ec2.AssociateRouteTableInput{
		RouteTableId: rtOutput.RouteTable.RouteTableId,
		SubnetId:     aws.String(cache.Subnetid),
	}
	if _, err = p.ec2.AssociateRouteTable(ctx, assocInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error associating private route table: %w", err)
	}

	// Route 0.0.0.0/0 to NAT Gateway
	routeInput := &ec2.CreateRouteInput{
		RouteTableId:         rtOutput.RouteTable.RouteTableId,
		DestinationCidrBlock: aws.String("0.0.0.0/0"),
		NatGatewayId:         aws.String(cache.NatGatewayid),
	}
	if _, err = p.ec2.CreateRoute(ctx, routeInput); err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating private route: %w", err)
	}

	cancelLoading(nil)
	return nil
}
