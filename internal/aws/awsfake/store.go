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

// Package awsfake provides a stateful, in-memory fake of the AWS EC2, ELBv2,
// SSM, EKS, IAM, Service Quotas, Classic ELB and STS clients used by the holodeck
// aws and eks providers and the cleaner. It implements the
// internal/aws.{EC2Client,ELBv2Client,SSMClient,EKSClient,IAMClient,STSClient,
// ServiceQuotasClient,ELBClient} interfaces so it can be injected through the
// callers' client options, letting the real provisioning/teardown code run
// credential-free against an observable resource store.
//
// The fake is AWS's documented interface-mock pattern (AWS ships no official Go
// SDK v2 mocks): https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/unit-testing.html
package awsfake

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing/types"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
)

// Fake bundles the fake clients over one shared Store so a single test can
// drive create/describe/delete across every service and observe the
// resulting resource state.
type Fake struct {
	Store         *Store
	EC2           *FakeEC2
	ELBv2         *FakeELBv2
	SSM           *FakeSSM
	EKS           *FakeEKS
	IAM           *FakeIAM
	ServiceQuotas *FakeServiceQuotas
	ELB           *FakeELB
	STS           *FakeSTS
}

// New returns a Fake with permissive, seeded defaults: a small image catalog
// (including two Ubuntu images with distinct creation dates), an instance-type
// catalog covering the repo's test configs, and empty resource maps.
func New() *Fake {
	s := newStore()
	return &Fake{
		Store:         s,
		EC2:           &FakeEC2{store: s},
		ELBv2:         &FakeELBv2{store: s},
		SSM:           &FakeSSM{store: s},
		EKS:           &FakeEKS{store: s},
		IAM:           &FakeIAM{store: s},
		ServiceQuotas: &FakeServiceQuotas{store: s},
		ELB:           &FakeELB{store: s},
		STS:           &FakeSTS{store: s},
	}
}

// Store is the in-memory resource database shared by the fake clients. All
// access is guarded by mu; the fake client methods lock it at entry, so the
// unexported record/failure/nextID helpers assume the lock is already held.
type Store struct {
	mu sync.Mutex

	// EC2 resources.
	Vpcs              map[string]*ec2types.Vpc
	Subnets           map[string]*ec2types.Subnet
	InternetGateways  map[string]*ec2types.InternetGateway
	RouteTables       map[string]*ec2types.RouteTable
	SecurityGroups    map[string]*ec2types.SecurityGroup
	Instances         map[string]*ec2types.Instance
	NatGateways       map[string]*ec2types.NatGateway
	Addresses         map[string]*ec2types.Address
	NetworkInterfaces map[string]*ec2types.NetworkInterface
	Volumes           map[string]*ec2types.Volume

	// EKS resources: clusters keyed by name, node groups by
	// "<cluster>/<nodegroup>".
	Clusters   map[string]*ekstypes.Cluster
	Nodegroups map[string]*ekstypes.Nodegroup

	// IAM roles keyed by name, and the managed-policy ARNs attached to each
	// role in attach order.
	Roles            map[string]*iamtypes.Role
	AttachedPolicies map[string][]string

	// Classic ELB load balancers keyed by name.
	ClassicLoadBalancers map[string]*elbtypes.LoadBalancerDescription

	// ELBv2 resources (load balancers/target groups/listeners keyed by ARN).
	LoadBalancers     map[string]*elbv2types.LoadBalancer
	TargetGroups      map[string]*elbv2types.TargetGroup
	Listeners         map[string]*elbv2types.Listener
	RegisteredTargets map[string][]elbv2types.TargetDescription

	// Tags of the ELBv2 load balancers and target groups, keyed by ARN, and
	// of the Classic load balancers, keyed by name: DescribeTags reads them.
	ELBv2Tags               map[string][]elbv2types.Tag
	ClassicLoadBalancerTags map[string][]elbtypes.Tag

	// SSM parameters.
	Parameters map[string]string

	// Seed data (excluded from ResourceCounts/Empty).
	Images            []ec2types.Image
	InstanceTypes     map[string][]ec2types.ArchitectureType
	AvailabilityZones []ec2types.AvailabilityZone

	// Per-instance-type overrides for filtered DescribeInstanceTypes queries:
	// explicit architectures (bypassing the prefix heuristic) and types marked
	// as not offered (so a filtered query returns no results).
	instanceTypeArchs   map[string][]ec2types.ArchitectureType
	absentInstanceTypes map[string]bool

	// Per-instance-type Availability Zone offerings for
	// DescribeInstanceTypeOfferings. Types without an entry are offered in
	// every standard zone of AvailabilityZones, unless seeded absent.
	instanceTypeZones map[string][]string

	// Instance types TerminateInstances refuses SkipOsShutdown for
	// (SeedInstanceTypeXen).
	xenInstanceTypes map[string]bool

	// Per-instance-type GPU and vCPU data for DescribeInstanceTypes. Types
	// without an entry report 2 vCPUs and no GPU.
	instanceTypeGPUs map[string]gpuSeed

	// Service Quotas values keyed by "<serviceCode>/<quotaCode>".
	serviceQuotas map[string]float64

	// Recorder + fault injection + id generator. callLog holds every recorded
	// method name in call order.
	calls    map[string]int
	callLog  []string
	inputs   map[string][]any
	failures map[string][]error
	counter  int

	// now stamps Cluster.CreatedAt, Nodegroup.CreatedAt and Role.CreateDate.
	now func() time.Time

	// account is the account ID STS GetCallerIdentity reports (SetAccount).
	account string

	// Scripted EKS transitions. eksCreatePolls and eksDeletePolls apply to
	// every later create and delete; clusterPolls and nodegroupPolls hold, per
	// resource key, the remaining describes that report CREATING or DELETING.
	// clusterEndpoints holds the endpoint each CREATING cluster gets once it is
	// ACTIVE, and nextEndpoint the one-shot SeedNextClusterEndpoint value.
	eksCreatePolls   int
	eksDeletePolls   int
	clusterPolls     map[string]int
	nodegroupPolls   map[string]int
	clusterEndpoints map[string]clusterEndpoint
	nextEndpoint     *clusterEndpoint

	// strictDependencies makes DeleteRouteTable refuse a route table that
	// still has a subnet association (StrictDependencies).
	strictDependencies bool

	// strictSecurityGroups makes DeleteSecurityGroup and DeleteVpc refuse one
	// that is still in use (StrictSecurityGroups).
	strictSecurityGroups bool

	// strictLoadBalancers applies the ELBv2 delete rules (StrictLoadBalancers).
	strictLoadBalancers bool

	// Scripted NAT gateway state (createNATGateway poll loop). natScript is the
	// one-shot directive consumed by the next CreateNatGateway; natPending holds
	// each scripted gateway's remaining pending observations and natFinal the
	// state it flips to once they are exhausted.
	natScript  *natScript
	natPending map[string]int
	natFinal   map[string]ec2types.NatGatewayState

	// Scripted teardown transitions (delete poll loops). natDeleteScript is a
	// one-shot directive for the next DeleteNatGateway; natDeleting/eniDraining
	// hold, per resource id, the remaining describe observations that report the
	// resource still tearing down before it is removed from the store.
	natDeleteScript *int
	natDeleting     map[string]int
	eniDraining     map[string]int

	// retainDeletedNATs keeps a deleted NAT gateway in NatGateways in state
	// deleted instead of removing it (RetainDeletedNatGateways).
	retainDeletedNATs bool
}

// natScript is a one-shot directive for the next CreateNatGateway.
type natScript struct {
	pendingPolls int
	final        ec2types.NatGatewayState
}

func newStore() *Store {
	s := &Store{
		Vpcs:                map[string]*ec2types.Vpc{},
		Subnets:             map[string]*ec2types.Subnet{},
		InternetGateways:    map[string]*ec2types.InternetGateway{},
		RouteTables:         map[string]*ec2types.RouteTable{},
		SecurityGroups:      map[string]*ec2types.SecurityGroup{},
		Instances:           map[string]*ec2types.Instance{},
		NatGateways:         map[string]*ec2types.NatGateway{},
		Addresses:           map[string]*ec2types.Address{},
		NetworkInterfaces:   map[string]*ec2types.NetworkInterface{},
		LoadBalancers:       map[string]*elbv2types.LoadBalancer{},
		TargetGroups:        map[string]*elbv2types.TargetGroup{},
		Listeners:           map[string]*elbv2types.Listener{},
		RegisteredTargets:   map[string][]elbv2types.TargetDescription{},
		Parameters:          map[string]string{},
		InstanceTypes:       map[string][]ec2types.ArchitectureType{},
		instanceTypeArchs:   map[string][]ec2types.ArchitectureType{},
		absentInstanceTypes: map[string]bool{},
		instanceTypeZones:   map[string][]string{},
		xenInstanceTypes:    map[string]bool{},
		calls:               map[string]int{},
		inputs:              map[string][]any{},
		failures:            map[string][]error{},
		natPending:          map[string]int{},
		natFinal:            map[string]ec2types.NatGatewayState{},
		natDeleting:         map[string]int{},
		eniDraining:         map[string]int{},

		// Volumes, EKS, IAM, Service Quotas and Classic ELB state.
		Volumes:              map[string]*ec2types.Volume{},
		Clusters:             map[string]*ekstypes.Cluster{},
		Nodegroups:           map[string]*ekstypes.Nodegroup{},
		Roles:                map[string]*iamtypes.Role{},
		AttachedPolicies:     map[string][]string{},
		ClassicLoadBalancers: map[string]*elbtypes.LoadBalancerDescription{},
		instanceTypeGPUs:     map[string]gpuSeed{},
		serviceQuotas:        map[string]float64{},
		now:                  time.Now,
		account:              fakeAccount,
		eksCreatePolls:       1,
		eksDeletePolls:       1,
		clusterPolls:         map[string]int{},
		nodegroupPolls:       map[string]int{},
		clusterEndpoints:     map[string]clusterEndpoint{},
	}
	s.ELBv2Tags = map[string][]elbv2types.Tag{}
	s.ClassicLoadBalancerTags = map[string][]elbtypes.Tag{}
	s.seed()
	return s
}

// defaultAMI is returned by SSM GetParameter for unseeded parameter names and
// is also seeded into the image catalog so downstream DescribeImages lookups
// (describeImageArch/describeImageRootDevice) resolve.
const defaultAMI = "ami-fake0000"

func (s *Store) seed() {
	// Image catalog: a generic default plus two Ubuntu images with distinct
	// creation dates so setAMI's latest-selection is exercised.
	s.Images = []ec2types.Image{
		{
			ImageId:        aws.String(defaultAMI),
			Name:           aws.String("holodeck-fake-default"),
			CreationDate:   aws.String("2022-01-01T00:00:00.000Z"),
			Architecture:   ec2types.ArchitectureValuesX8664,
			RootDeviceName: aws.String("/dev/xvda"),
			State:          ec2types.ImageStateAvailable,
			OwnerId:        aws.String("099720109477"),
		},
		{
			ImageId:        aws.String("ami-fake0001"),
			Name:           aws.String("ubuntu/images/hvm-ssd/ubuntu-jammy-22.04-amd64-server-20230101"),
			CreationDate:   aws.String("2023-01-01T00:00:00.000Z"),
			Architecture:   ec2types.ArchitectureValuesX8664,
			RootDeviceName: aws.String("/dev/sda1"),
			State:          ec2types.ImageStateAvailable,
			OwnerId:        aws.String("099720109477"),
		},
		{
			ImageId:        aws.String("ami-fake0002"),
			Name:           aws.String("ubuntu/images/hvm-ssd/ubuntu-jammy-22.04-amd64-server-20240601"),
			CreationDate:   aws.String("2024-06-01T00:00:00.000Z"),
			Architecture:   ec2types.ArchitectureValuesX8664,
			RootDeviceName: aws.String("/dev/sda1"),
			State:          ec2types.ImageStateAvailable,
			OwnerId:        aws.String("099720109477"),
		},
	}

	// Instance-type catalog covering the types used across tests/data configs so
	// checkInstanceTypes (which lists all types, no filter) validates against the
	// fake. Additional types are echoed permissively by DescribeInstanceTypes
	// when queried by explicit InstanceTypes filter.
	for _, t := range []string{
		"t3.medium", "t3.large", "t3.xlarge",
		"m4.xlarge", "m5.xlarge", "c5.xlarge",
		"g4dn.xlarge", "g5.xlarge", "g5g.xlarge",
		"g4ad.xlarge",
	} {
		s.InstanceTypes[t] = archsFor(t)
	}

	// GPU and vCPU data for the GPU types above and p4d.24xlarge; every other
	// type reports 2 vCPUs and no GPU. p4d.24xlarge stays out of the no-filter
	// catalog (aws provider tests use it as a type the region does not offer);
	// filtered DescribeInstanceTypes queries still describe it.
	s.instanceTypeGPUs["g4dn.xlarge"] = gpuSeed{manufacturer: "NVIDIA", gpus: 1, vcpus: 4}
	s.instanceTypeGPUs["g5.xlarge"] = gpuSeed{manufacturer: "NVIDIA", gpus: 1, vcpus: 4}
	s.instanceTypeGPUs["g5g.xlarge"] = gpuSeed{manufacturer: "NVIDIA", gpus: 1, vcpus: 4}
	s.instanceTypeGPUs["g4ad.xlarge"] = gpuSeed{manufacturer: "AMD", gpus: 1, vcpus: 4}
	s.instanceTypeGPUs["p4d.24xlarge"] = gpuSeed{manufacturer: "NVIDIA", gpus: 8, vcpus: 96}

	// Service Quotas the eks preflight reads: VPCs per Region, and running
	// On-Demand Standard and G and VT instance vCPUs.
	s.serviceQuotas[quotaKey("vpc", "L-F678F1CE")] = 5
	s.serviceQuotas[quotaKey("ec2", "L-DB2E81BA")] = 64
	s.serviceQuotas[quotaKey("ec2", "L-417A185B")] = 96

	for _, zoneName := range []string{"us-west-2a", "us-west-2b", "us-west-2c", "us-west-2d"} {
		s.AvailabilityZones = append(s.AvailabilityZones, ec2types.AvailabilityZone{
			ZoneName:   aws.String(zoneName),
			ZoneType:   aws.String("availability-zone"),
			State:      ec2types.AvailabilityZoneStateAvailable,
			RegionName: aws.String("us-west-2"),
		})
	}
}

// nextID returns a unique, deterministic id for the given prefix
// (e.g. nextID("vpc") -> "vpc-fake0001"). Callers must hold mu.
func (s *Store) nextID(prefix string) string {
	s.counter++
	return fmt.Sprintf("%s-fake%04d", prefix, s.counter)
}

// record increments the call counter for method and, when a method passes its
// params, appends them to the per-method input log observable via Inputs.
// Every fake client method records its params. Callers must hold mu.
func (s *Store) record(method string, input ...any) {
	s.calls[method]++
	s.callLog = append(s.callLog, method)
	if len(input) > 0 {
		s.inputs[method] = append(s.inputs[method], input[0])
	}
}

// Inputs returns, in call order, the input parameters recorded for method.
// Every fake client method records its params, so this is the observable
// equivalent of the per-method capture closures the provider unit tests
// previously used. Each element is the concrete *ec2.XxxInput /
// *elasticloadbalancingv2.XxxInput / *ssm.XxxInput passed by the caller; it is
// nil if method was never called.
func (s *Store) Inputs(method string) []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.inputs[method]) == 0 {
		return nil
	}
	return append([]any(nil), s.inputs[method]...)
}

// SeedNextNatGatewayState scripts the state reported by the next NAT gateway
// created via CreateNatGateway: it is created (and reported by
// DescribeNatGateways) as pending for the first pendingPolls observations, then
// flips to final. With pendingPolls==0 the gateway is created directly in final.
// The directive is one-shot; without it NAT gateways are created available.
// It exists to drive createNATGateway's poll loop (wait-for-available and
// fail-on-failed) which a single immediate-available response cannot exercise.
func (s *Store) SeedNextNatGatewayState(pendingPolls int, final ec2types.NatGatewayState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.natScript = &natScript{pendingPolls: pendingPolls, final: final}
}

// SeedNextNatGatewayDeleteState scripts the next DeleteNatGateway so the gateway
// lingers in "deleting" for deletingPolls DescribeNatGateways observations
// before it is removed (subsequent describes report it gone), driving
// deleteNATGateway's wait-for-deleted poll loop. Without it, DeleteNatGateway
// removes the gateway immediately.
func (s *Store) SeedNextNatGatewayDeleteState(deletingPolls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	polls := deletingPolls
	s.natDeleteScript = &polls
}

// RetainDeletedNatGateways makes a deleted NAT gateway stay in NatGateways in
// state deleted, with its tags, VPC and addresses, as EC2 reports a deleted
// gateway for about an hour after the delete. DescribeNatGateways returns it;
// Empty and ResourceCounts do not count it. Without it a deleted gateway is
// removed.
func (s *Store) RetainDeletedNatGateways() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retainDeletedNATs = true
}

// SeedDrainingENI adds an in-use network interface to vpcID that
// DescribeNetworkInterfaces reports as in-use (blocking) for the first
// blockingPolls observations, then removes — driving waitForENIsDrained's
// re-poll loop. It returns the interface id.
func (s *Store) SeedDrainingENI(vpcID string, blockingPolls int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextID("eni")
	s.NetworkInterfaces[id] = &ec2types.NetworkInterface{
		NetworkInterfaceId: aws.String(id),
		VpcId:              aws.String(vpcID),
		Status:             ec2types.NetworkInterfaceStatusInUse,
	}
	s.eniDraining[id] = blockingPolls
	return id
}

// ownerOf returns owner, or the store's account when owner is nil: the fake
// reports its account as the owner of an EC2 resource that does not set
// one. Callers must hold mu.
func (s *Store) ownerOf(owner *string) *string {
	if owner != nil {
		return owner
	}
	return aws.String(s.account)
}

// failure pops and returns the next injected error for method (FIFO), or nil.
// Callers must hold mu.
func (s *Store) failure(method string) error {
	q := s.failures[method]
	if len(q) == 0 {
		return nil
	}
	err := q[0]
	s.failures[method] = q[1:]
	return err
}

// FailNext queues a one-shot error for the next call to method. Multiple calls
// queue FIFO. The method name is the EC2/ELBv2/SSM API name (e.g. "CreateSubnet").
func (s *Store) FailNext(method string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[method] = append(s.failures[method], err)
}

// CallsTo returns how many times method has been invoked on the fake.
func (s *Store) CallsTo(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

// CallLog returns every recorded method name in call order. Teardown tests
// read it to assert the order of deletes across services.
func (s *Store) CallLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.callLog...)
}

// CallCount returns how many calls the fake has recorded across all methods.
func (s *Store) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.callLog)
}

// SetClock replaces the clock that stamps Cluster.CreatedAt,
// Nodegroup.CreatedAt and Role.CreateDate; the default is time.Now. A nil now
// restores the default.
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	s.now = now
}

// StrictDependencies makes DeleteRouteTable fail with "DependencyViolation"
// while the route table still has a non-main subnet association, as the real
// API does. It is opt-in: the aws provider's create rollback deletes its
// route table before the subnets (NVIDIA/holodeck#952), so on by default it
// would turn the mock E2E rollback entries red.
func (s *Store) StrictDependencies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.strictDependencies = true
}

// StrictSecurityGroups makes two deletes fail with "DependencyViolation", as
// the real API does: DeleteSecurityGroup while a rule of another security
// group names the group, and DeleteVpc while the VPC still has a security
// group other than the default one. It is opt-in: a rollback test of the aws
// provider leaves another party's group in the VPC and expects the VPC's
// delete to succeed.
func (s *Store) StrictSecurityGroups() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.strictSecurityGroups = true
}

// StrictLoadBalancers makes the ELBv2 deletes follow the API reference:
// DeleteLoadBalancer also deletes the load balancer's listeners; a target
// group lists a load balancer only while one of its listeners forwards to
// the group, so DeleteListener and DeleteLoadBalancer unlink it;
// DeleteTargetGroup fails with "ResourceInUse" while a listener forwards to
// the group; and DeleteSubnet fails with "DependencyViolation" while a load
// balancer uses the subnet. It is opt-in: pkg/cleanup lists a load
// balancer's target groups after deleting its listeners, and its tests
// expect that list to still hold them.
func (s *Store) StrictLoadBalancers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.strictLoadBalancers = true
}

// SeedImage adds an image to the catalog returned by DescribeImages.
func (s *Store) SeedImage(img ec2types.Image) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Images = append(s.Images, img)
}

// SeedParameter seeds an SSM parameter value returned by GetParameter.
func (s *Store) SeedParameter(name, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Parameters[name] = value
}

// SeedInstanceType adds an instance type to the no-filter catalog returned by
// DescribeInstanceTypes (architecture inferred from the type prefix).
func (s *Store) SeedInstanceType(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.InstanceTypes[name] = archsFor(name)
}

// SeedInstanceTypeArchs registers explicit supported architectures for an
// instance type, overriding the prefix heuristic in DescribeInstanceTypes'
// filtered (InstanceTypes) responses. It models types whose architecture the
// heuristic cannot infer, e.g. mac variants or multi-architecture types.
func (s *Store) SeedInstanceTypeArchs(name string, archs ...ec2types.ArchitectureType) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instanceTypeArchs[name] = archs
}

// SeedInstanceTypeAbsent marks an instance type as not offered, so a filtered
// DescribeInstanceTypes query for it returns no results — the
// region-unavailable case the provider treats as "instance type not found".
func (s *Store) SeedInstanceTypeAbsent(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.absentInstanceTypes[name] = true
}

// SeedInstanceTypeZones restricts the Availability Zones in which
// DescribeInstanceTypeOfferings reports an instance type as offered. Passing
// no zones models a type that no zone in the region offers.
func (s *Store) SeedInstanceTypeZones(name string, zoneNames ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.instanceTypeZones[name] = zoneNames
}

// SeedInstanceTypeXen marks an instance type as a Xen one: TerminateInstances
// with SkipOsShutdown then fails with the error EC2 returns, and terminates
// nothing, when any instance it names is of that type.
func (s *Store) SeedInstanceTypeXen(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.xenInstanceTypes[name] = true
}

// SeedAvailabilityZone adds a zone to the DescribeAvailabilityZones catalog,
// e.g. a Local Zone (ZoneType "local-zone") or a zone in a non-available state.
func (s *Store) SeedAvailabilityZone(zone ec2types.AvailabilityZone) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.AvailabilityZones = append(s.AvailabilityZones, zone)
}

// SeedAvailabilityZoneState changes the state DescribeAvailabilityZones
// reports for an already-seeded zone. DescribeInstanceTypeOfferings ignores
// zone state, so the zone keeps being listed as offering instance types.
func (s *Store) SeedAvailabilityZoneState(zoneName string, state ec2types.AvailabilityZoneState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.AvailabilityZones {
		if aws.ToString(s.AvailabilityZones[i].ZoneName) == zoneName {
			s.AvailabilityZones[i].State = state
		}
	}
}

// zonesOffering returns the zones that offer an instance type. Callers must
// hold mu.
func (s *Store) zonesOffering(instanceType string) []string {
	if zoneNames, ok := s.instanceTypeZones[instanceType]; ok {
		return zoneNames
	}
	if s.absentInstanceTypes[instanceType] {
		return nil
	}
	var zoneNames []string
	for _, zone := range s.AvailabilityZones {
		if aws.ToString(zone.ZoneType) == "availability-zone" {
			zoneNames = append(zoneNames, aws.ToString(zone.ZoneName))
		}
	}
	return zoneNames
}

// SetImages replaces the DescribeImages catalog (clearing the seeded default
// images) so a test can present exactly the AMIs a resolution path should see.
func (s *Store) SetImages(imgs ...ec2types.Image) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Images = append([]ec2types.Image(nil), imgs...)
}

// SetInstanceTypeCatalog replaces the no-filter DescribeInstanceTypes catalog
// (the types checkInstanceTypes scans) with exactly the given types, clearing
// the seeded defaults. Passing none yields an empty catalog — the
// region-unavailable case that makes checkInstanceTypes reject its type.
func (s *Store) SetInstanceTypeCatalog(names ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.InstanceTypes = map[string][]ec2types.ArchitectureType{}
	for _, n := range names {
		s.InstanceTypes[n] = archsFor(n)
	}
}

// ResourceCounts returns the number of live (non-terminated/non-deleted)
// resources per kind. Seed data (images, instance types, SSM parameters) is
// excluded. Keys are stable and consumed by the E2E suite.
func (s *Store) ResourceCounts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.countsLocked()
}

// Empty reports whether all live resource counts are zero.
func (s *Store) Empty() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.countsLocked() {
		if v > 0 {
			return false
		}
	}
	return true
}

func (s *Store) countsLocked() map[string]int {
	liveInstances := 0
	for _, inst := range s.Instances {
		if inst.State == nil || inst.State.Name != ec2types.InstanceStateNameTerminated {
			liveInstances++
		}
	}
	liveNATs := 0
	for _, nat := range s.NatGateways {
		if nat.State != ec2types.NatGatewayStateDeleted {
			liveNATs++
		}
	}
	return map[string]int{
		"vpcs":              len(s.Vpcs),
		"subnets":           len(s.Subnets),
		"internetgateways":  len(s.InternetGateways),
		"routetables":       len(s.RouteTables),
		"securitygroups":    len(s.SecurityGroups),
		"instances":         liveInstances,
		"natgateways":       liveNATs,
		"addresses":         len(s.Addresses),
		"networkinterfaces": len(s.NetworkInterfaces),
		"loadbalancers":     len(s.LoadBalancers),
		"targetgroups":      len(s.TargetGroups),
		"listeners":         len(s.Listeners),

		// Resources an eks environment adds.
		"clusters":             len(s.Clusters),
		"nodegroups":           len(s.Nodegroups),
		"roles":                len(s.Roles),
		"volumes":              len(s.Volumes),
		"classicloadbalancers": len(s.ClassicLoadBalancers),
	}
}

// archsFor returns the supported architectures for an instance type, matching
// the provider's inferArchFromInstanceType heuristic: arm64-only families
// (g5g/c6g/m6g/t4g) report arm64, everything else reports x86_64.
func archsFor(instanceType string) []ec2types.ArchitectureType {
	for _, p := range []string{"g5g", "c6g", "m6g", "t4g", "c7g", "m7g", "r6g", "r7g"} {
		if strings.HasPrefix(instanceType, p) {
			return []ec2types.ArchitectureType{ec2types.ArchitectureTypeArm64}
		}
	}
	return []ec2types.ArchitectureType{ec2types.ArchitectureTypeX8664}
}

// tagsFromSpecs flattens TagSpecifications into a single tag slice.
func tagsFromSpecs(specs []ec2types.TagSpecification) []ec2types.Tag {
	var tags []ec2types.Tag
	for _, spec := range specs {
		tags = append(tags, spec.Tags...)
	}
	return tags
}

// notFound builds an error whose text contains the exact AWS error-code
// substring the provider's idempotent-delete branches match on.
func notFound(code, id string) error {
	return fmt.Errorf("%s: resource %s not found", code, id)
}
