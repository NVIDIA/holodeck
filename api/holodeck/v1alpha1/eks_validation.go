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

package v1alpha1

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

// eksMaxLabelLength is the EKS limit on a node group label key or value.
const eksMaxLabelLength = 63

// eksAMITypes returns the node group AMI types Holodeck supports, in the
// order the rejection message lists them.
func eksAMITypes() []EKSAMIType {
	return []EKSAMIType{
		EKSAMIAL2023X8664Standard,
		EKSAMIAL2023ARM64Standard,
		EKSAMIAL2023X8664NVIDIA,
		EKSAMIAL2023ARM64NVIDIA,
	}
}

// Validate checks the rules that need no cloud call and returns the first one
// that fails. For provider eks it requires a valid spec.eks and rejects every
// field that the eks provider would otherwise ignore; under any other provider
// it rejects spec.eks and an invalid
// spec.cluster.workers.nodePortAllowedCidrs.
func (e *Environment) Validate() error {
	s := &e.Spec
	if s.Provider != ProviderEKS {
		if s.EKS != nil {
			return errors.New("spec.eks is only supported for provider eks")
		}
		if s.Cluster != nil && s.Cluster.Workers != nil {
			return s.Cluster.Workers.ValidateNodePortAllowedCIDRs()
		}
		return nil
	}
	if s.EKS == nil {
		return errors.New("spec.eks is required for provider eks")
	}
	if err := s.EKS.validate(); err != nil {
		return err
	}
	return s.validateEKSUnsupported()
}

func (s *EKSSpec) validate() error {
	if s.Region == "" {
		return errors.New("spec.eks.region is required")
	}
	if len(s.NodeGroups) == 0 {
		return errors.New("spec.eks.nodeGroups must have at least one entry")
	}
	seen := make(map[string]struct{}, len(s.NodeGroups))
	for i := range s.NodeGroups {
		if err := s.NodeGroups[i].validate(i, seen); err != nil {
			return err
		}
	}
	for i, cidr := range s.EndpointAccessCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("spec.eks.endpointAccessCidrs[%d] %q is not a CIDR", i, cidr)
		}
	}
	return nil
}

// validate checks node group i; seen holds the names of the groups before it.
func (ng *EKSNodeGroupSpec) validate(i int, seen map[string]struct{}) error {
	field := fmt.Sprintf("spec.eks.nodeGroups[%d]", i)
	if ng.Name == "" {
		return fmt.Errorf("%s.name is required", field)
	}
	if _, dup := seen[ng.Name]; dup {
		return fmt.Errorf("%s.name %q is duplicated", field, ng.Name)
	}
	seen[ng.Name] = struct{}{}
	if ng.InstanceType == "" {
		return fmt.Errorf("%s.instanceType is required", field)
	}
	if ng.Count < 1 {
		return fmt.Errorf("%s.count must be at least 1", field)
	}
	if ng.DiskSizeGB < 0 {
		return fmt.Errorf("%s.diskSizeGB must be positive", field)
	}
	if ng.AMIType != "" && !slices.Contains(eksAMITypes(), ng.AMIType) {
		names := make([]string, 0, len(eksAMITypes()))
		for _, t := range eksAMITypes() {
			names = append(names, string(t))
		}
		return fmt.Errorf("%s.amiType %q is not supported; use one of %s",
			field, ng.AMIType, strings.Join(names, ", "))
	}
	// Sorted, so the same file always reports the same label.
	for _, k := range slices.Sorted(maps.Keys(ng.Labels)) {
		if n := utf8.RuneCountInString(k); n < 1 || n > eksMaxLabelLength {
			return fmt.Errorf("%s.labels key %q must be 1-%d characters", field, k, eksMaxLabelLength)
		}
		if n := utf8.RuneCountInString(ng.Labels[k]); n < 1 || n > eksMaxLabelLength {
			return fmt.Errorf("%s.labels[%q] value must be 1-%d characters", field, k, eksMaxLabelLength)
		}
	}
	return nil
}

// validateEKSUnsupported rejects the fields the eks provider has no use for,
// so a setting is never silently ignored.
func (s *EnvironmentSpec) validateEKSUnsupported() error {
	unsupported := []struct {
		set   bool
		field string
	}{
		{!isUnset(reflect.ValueOf(s.Instance)), "spec.instance"},
		{s.Cluster != nil, "spec.cluster"},
		{s.LoadBalancer != nil, "spec.loadBalancer"},
		{len(s.CustomTemplates) > 0, "spec.customTemplates"},
		{!isUnset(reflect.ValueOf(s.Kernel)), "spec.kernel"},
		{!isUnset(reflect.ValueOf(s.Auth)), "spec.auth"},
		{s.NVIDIADriver.Install, "spec.nvidiaDriver.install"},
		{s.ContainerRuntime.Install, "spec.containerRuntime.install"},
		{s.NVIDIAContainerToolkit.Install, "spec.nvidiaContainerToolkit.install"},
		{s.Kubernetes.Install, "spec.kubernetes.install"},
	}
	for _, u := range unsupported {
		if u.set {
			return fmt.Errorf("%s is not supported for provider eks", u.field)
		}
	}
	return nil
}

// isUnset reports whether v carries no setting: a zero scalar, a nil pointer
// or interface, an empty slice or map, or a struct whose fields are all unset.
// An empty slice counts as unset because YAML `ingressIpRanges: []` sets
// nothing.
func isUnset(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		return v.Len() == 0
	case reflect.Struct:
		for i := range v.NumField() {
			if !isUnset(v.Field(i)) {
				return false
			}
		}
		return true
	default:
		return v.IsZero()
	}
}
