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
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/NVIDIA/holodeck/internal/logger"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
)

// isNLBNotFoundError returns true if the error indicates the load balancer doesn't exist.
func isNLBNotFoundError(errMsg string) bool {
	return strings.Contains(errMsg, "LoadBalancerNotFound")
}

// isTargetGroupNotFoundError returns true if the error indicates the target group doesn't exist.
func isTargetGroupNotFoundError(errMsg string) bool {
	return strings.Contains(errMsg, "TargetGroupNotFound")
}

// isListenerNotFoundError returns true if the error indicates the listener doesn't exist.
func isListenerNotFoundError(errMsg string) bool {
	return strings.Contains(errMsg, "ListenerNotFound")
}

const (
	// Port for Kubernetes API server
	k8sAPIPort = 6443
	// Health check settings for NLB target group
	healthCheckIntervalSeconds = 10
	healthCheckTimeoutSeconds  = 5
	healthyThresholdCount      = 2
	unhealthyThresholdCount    = 2
	// Timeout for ELBv2 API calls
	elbv2APITimeout = 2 * time.Minute
)

// elbv2MaxNameLen is the longest name AWS accepts for a load balancer or a
// target group.
const elbv2MaxNameLen = 32

// nlbName returns the name of the network load balancer of the environment
// named envName. Create and Delete both use it.
func nlbName(envName string) string {
	return elbv2Name(envName, "-nlb")
}

// targetGroupName returns the name of the Kubernetes API target group of the
// environment named envName. Create and Delete both use it.
func targetGroupName(envName string) string {
	return elbv2Name(envName, "-k8s-tg")
}

// elbv2Name appends suffix to envName, cutting envName so the result fits
// within elbv2MaxNameLen characters.
func elbv2Name(envName, suffix string) string {
	if maxLen := elbv2MaxNameLen - len(suffix); len(envName) > maxLen {
		envName = envName[:maxLen]
	}
	return envName + suffix
}

// createNLB creates a Network Load Balancer for HA control plane
func (p *Provider) createNLB(cache *ClusterCache) error {
	cancelLoading := p.log.Loading("Creating Network Load Balancer")

	lbType := elbv2types.LoadBalancerTypeEnumNetwork
	lbName := nlbName(p.ObjectMeta.Name)

	// Use the public subnet for the internal NLB (same subnet as instances)
	subnetIDs := []string{cache.PublicSubnetid}

	// Create load balancer — internal scheme avoids hairpin routing issues
	// where nodes connecting to the NLB's public IP get i/o timeouts
	createLBInput := &elasticloadbalancingv2.CreateLoadBalancerInput{
		Name:          aws.String(lbName),
		Type:          lbType,
		Subnets:       subnetIDs,
		Scheme:        elbv2types.LoadBalancerSchemeEnumInternal,
		IpAddressType: elbv2types.IpAddressTypeIpv4,
		Tags:          p.convertTagsToELBv2Tags(),
	}

	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	createLBOutput, err := p.elbv2.CreateLoadBalancer(ctx, createLBInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating load balancer: %w", err)
	}

	if len(createLBOutput.LoadBalancers) == 0 {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("load balancer creation returned no load balancers")
	}

	lb := createLBOutput.LoadBalancers[0]
	cache.LoadBalancerArn = aws.ToString(lb.LoadBalancerArn)
	cache.LoadBalancerDNS = aws.ToString(lb.DNSName)

	p.log.Info("Created Network Load Balancer: %s (%s)", cache.LoadBalancerDNS, cache.LoadBalancerArn)
	cancelLoading(nil)
	return nil
}

// createTargetGroup creates a target group for the Kubernetes API server (port 6443)
func (p *Provider) createTargetGroup(cache *ClusterCache) error {
	if cache.LoadBalancerArn == "" {
		return fmt.Errorf("load balancer ARN is required to create target group")
	}

	cancelLoading := p.log.Loading("Creating target group for Kubernetes API")

	tgName := targetGroupName(p.ObjectMeta.Name)

	// Create target group for Kubernetes API (port 6443)
	createTGInput := &elasticloadbalancingv2.CreateTargetGroupInput{
		Name:                       aws.String(tgName),
		Protocol:                   elbv2types.ProtocolEnumTcp,
		Port:                       aws.Int32(k8sAPIPort),
		VpcId:                      aws.String(cache.Vpcid),
		TargetType:                 elbv2types.TargetTypeEnumInstance,
		HealthCheckProtocol:        elbv2types.ProtocolEnumTcp,
		HealthCheckPort:            aws.String(fmt.Sprintf("%d", k8sAPIPort)),
		HealthCheckIntervalSeconds: aws.Int32(healthCheckIntervalSeconds),
		HealthCheckTimeoutSeconds:  aws.Int32(healthCheckTimeoutSeconds),
		HealthyThresholdCount:      aws.Int32(healthyThresholdCount),
		UnhealthyThresholdCount:    aws.Int32(unhealthyThresholdCount),
		Tags:                       p.convertTagsToELBv2Tags(),
	}

	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	createTGOutput, err := p.elbv2.CreateTargetGroup(ctx, createTGInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error creating target group: %w", err)
	}

	if len(createTGOutput.TargetGroups) == 0 {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("target group creation returned no target groups")
	}

	tg := createTGOutput.TargetGroups[0]
	cache.TargetGroupArn = aws.ToString(tg.TargetGroupArn)

	p.log.Info("Created target group: %s", cache.TargetGroupArn)
	cancelLoading(nil)
	return nil
}

// createListener creates a listener on the load balancer forwarding to the target group
func (p *Provider) createListener(cache *ClusterCache) error {
	if cache.LoadBalancerArn == "" || cache.TargetGroupArn == "" {
		return fmt.Errorf("load balancer ARN and target group ARN are required")
	}

	createListenerInput := &elasticloadbalancingv2.CreateListenerInput{
		LoadBalancerArn: aws.String(cache.LoadBalancerArn),
		Protocol:        elbv2types.ProtocolEnumTcp,
		Port:            aws.Int32(k8sAPIPort),
		DefaultActions: []elbv2types.Action{
			{
				Type: elbv2types.ActionTypeEnumForward,
				ForwardConfig: &elbv2types.ForwardActionConfig{
					TargetGroups: []elbv2types.TargetGroupTuple{
						{
							TargetGroupArn: aws.String(cache.TargetGroupArn),
						},
					},
				},
			},
		},
		Tags: p.convertTagsToELBv2Tags(),
	}

	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	_, err := p.elbv2.CreateListener(ctx, createListenerInput)
	if err != nil {
		return fmt.Errorf("error creating listener: %w", err)
	}

	p.log.Info("Created listener on port %d", k8sAPIPort)
	return nil
}

// registerTargets registers control-plane instances with the load balancer target group
func (p *Provider) registerTargets(cache *ClusterCache) error {
	if cache.TargetGroupArn == "" {
		return fmt.Errorf("target group ARN is required")
	}

	if len(cache.ControlPlaneInstances) == 0 {
		return fmt.Errorf("no control-plane instances to register")
	}

	cancelLoading := p.log.Loading("Registering control-plane instances with load balancer")

	// Build target list from control-plane instances
	targets := make([]elbv2types.TargetDescription, 0, len(cache.ControlPlaneInstances))
	for _, inst := range cache.ControlPlaneInstances {
		if inst.InstanceID == "" {
			continue
		}
		targets = append(targets, elbv2types.TargetDescription{
			Id:   aws.String(inst.InstanceID),
			Port: aws.Int32(k8sAPIPort),
		})
	}

	if len(targets) == 0 {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("no valid control-plane instances to register")
	}

	registerInput := &elasticloadbalancingv2.RegisterTargetsInput{
		TargetGroupArn: aws.String(cache.TargetGroupArn),
		Targets:        targets,
	}

	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	_, err := p.elbv2.RegisterTargets(ctx, registerInput)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return fmt.Errorf("error registering targets: %w", err)
	}

	p.log.Info("Registered %d control-plane instance(s) with load balancer", len(targets))
	cancelLoading(nil)
	return nil
}

// deleteNLB deletes the listeners of the Network Load Balancer, its target
// group, then the load balancer. A failed step does not stop the next one:
// it returns the errors of every step, so the cache file keeps what is left
// and a later delete finishes. Deleting the load balancer also deletes the
// listeners a failed step left.
func (p *Provider) deleteNLB(cache *ClusterCache) error {
	if cache.LoadBalancerArn == "" && cache.TargetGroupArn == "" {
		// No load balancer to delete
		return nil
	}

	cancelLoading := p.log.Loading("Deleting Network Load Balancer")
	err := errors.Join(
		p.deleteListener(cache),
		p.deleteTargetGroup(cache),
		p.deleteLoadBalancer(cache),
	)
	if err != nil {
		cancelLoading(logger.ErrLoadingFailed)
		return err
	}
	cancelLoading(nil)
	return nil
}

// deleteLoadBalancer deletes the load balancer.
func (p *Provider) deleteLoadBalancer(cache *ClusterCache) error {
	if cache.LoadBalancerArn == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	_, err := p.elbv2.DeleteLoadBalancer(ctx, &elasticloadbalancingv2.DeleteLoadBalancerInput{
		LoadBalancerArn: aws.String(cache.LoadBalancerArn),
	})
	if err != nil {
		if isNLBNotFoundError(err.Error()) {
			p.log.Info("Load balancer %s already deleted", cache.LoadBalancerArn)
			return nil
		}
		return fmt.Errorf("error deleting load balancer %s: %w", cache.LoadBalancerArn, err)
	}

	p.log.Info("Deleted Network Load Balancer: %s", cache.LoadBalancerArn)
	return nil
}

// deleteListener deletes the listeners of the load balancer. A failed delete
// does not stop the next one; it returns the errors of all of them.
func (p *Provider) deleteListener(cache *ClusterCache) error {
	if cache.LoadBalancerArn == "" {
		return nil
	}

	// Describe listeners to find the listener ARN
	describeInput := &elasticloadbalancingv2.DescribeListenersInput{
		LoadBalancerArn: aws.String(cache.LoadBalancerArn),
	}

	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	describeOutput, err := p.elbv2.DescribeListeners(ctx, describeInput)
	if err != nil {
		if isListenerNotFoundError(err.Error()) || isNLBNotFoundError(err.Error()) {
			return nil
		}
		return fmt.Errorf("error describing the listeners of load balancer %s: %w", cache.LoadBalancerArn, err)
	}

	// Delete all listeners
	var errs []error
	for _, listener := range describeOutput.Listeners {
		deleteInput := &elasticloadbalancingv2.DeleteListenerInput{
			ListenerArn: listener.ListenerArn,
		}

		ctxDel, cancelDel := context.WithTimeout(context.Background(), elbv2APITimeout)
		_, err := p.elbv2.DeleteListener(ctxDel, deleteInput)
		cancelDel()

		if err != nil {
			if isListenerNotFoundError(err.Error()) {
				p.log.Info("Listener %s already deleted", aws.ToString(listener.ListenerArn))
				continue
			}
			errs = append(errs, fmt.Errorf("error deleting listener %s: %w", aws.ToString(listener.ListenerArn), err))
		}
	}

	return errors.Join(errs...)
}

// deleteTargetGroup deletes the target group
func (p *Provider) deleteTargetGroup(cache *ClusterCache) error {
	if cache.TargetGroupArn == "" {
		return nil
	}

	// Describe targets to get current targets
	describeTargetsInput := &elasticloadbalancingv2.DescribeTargetHealthInput{
		TargetGroupArn: aws.String(cache.TargetGroupArn),
	}

	ctxTargets, cancelTargets := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancelTargets()

	targetsOutput, err := p.elbv2.DescribeTargetHealth(ctxTargets, describeTargetsInput)
	if err != nil && isTargetGroupNotFoundError(err.Error()) {
		return nil
	}
	if err == nil && len(targetsOutput.TargetHealthDescriptions) > 0 {
		targets := make([]elbv2types.TargetDescription, 0, len(targetsOutput.TargetHealthDescriptions))
		for _, th := range targetsOutput.TargetHealthDescriptions {
			if th.Target != nil {
				targets = append(targets, *th.Target)
			}
		}
		if len(targets) > 0 {
			deregisterInput := &elasticloadbalancingv2.DeregisterTargetsInput{
				TargetGroupArn: aws.String(cache.TargetGroupArn),
				Targets:        targets,
			}
			ctxDereg, cancelDereg := context.WithTimeout(context.Background(), elbv2APITimeout)
			if _, err := p.elbv2.DeregisterTargets(ctxDereg, deregisterInput); err != nil {
				p.log.Warning("Failed to deregister targets from %s: %v", cache.TargetGroupArn, err)
			}
			cancelDereg()
		}
	}

	// Delete target group
	deleteTGInput := &elasticloadbalancingv2.DeleteTargetGroupInput{
		TargetGroupArn: aws.String(cache.TargetGroupArn),
	}

	ctx, cancel := context.WithTimeout(context.Background(), elbv2APITimeout)
	defer cancel()

	_, err = p.elbv2.DeleteTargetGroup(ctx, deleteTGInput)
	if err != nil {
		if isTargetGroupNotFoundError(err.Error()) {
			p.log.Info("Target group %s already deleted", cache.TargetGroupArn)
			return nil
		}
		return fmt.Errorf("error deleting target group %s: %w", cache.TargetGroupArn, err)
	}

	return nil
}

// convertTagsToELBv2Tags converts EC2 tags to ELBv2 tags
func (p *Provider) convertTagsToELBv2Tags() []elbv2types.Tag {
	tags := make([]elbv2types.Tag, 0, len(p.Tags))
	for _, tag := range p.Tags {
		tags = append(tags, elbv2types.Tag{
			Key:   tag.Key,
			Value: tag.Value,
		})
	}
	return tags
}
