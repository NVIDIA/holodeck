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
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
)

// step is one stage of a create. run records in st every ID it creates and
// writes st to the cache file (checkpoint) as soon as the create call
// returns.
type step struct {
	name string
	run  func(ctx context.Context, st *v1alpha1.EKSStatus) error
}

// runSteps runs steps in order and writes st to the cache file after each
// one too. When a step, or a cache write, fails, it tears down everything st
// records and returns "create eks environment <cluster>: <cause>". The cache
// then says Terminated, or Degraded when the rollback fails too; that error
// is joined as "rollback: <err>", and the cache still names what is left.
func (p *Provider) runSteps(ctx context.Context, st *v1alpha1.EKSStatus, steps ...step) error {
	for _, s := range steps {
		p.log.Info("Creating %s for EKS cluster %s", s.name, p.clusterName)
		err := s.run(ctx, st)
		if err == nil {
			if werr := p.writeCache(st, envcache.Conditions(v1alpha1.ConditionProgressing,
				"v1alpha1.Creating", s.name+" created")); werr != nil {
				err = fmt.Errorf("write cache after %s: %w", s.name, werr)
			}
		}
		if err != nil {
			return p.rollback(ctx, st, fmt.Errorf("create eks environment %s: %w", p.clusterName, err))
		}
	}
	return nil
}

// rollback tears down what st records after cause, and records the outcome
// in the cache file.
func (p *Provider) rollback(ctx context.Context, st *v1alpha1.EKSStatus, cause error) error {
	p.log.Warning("%v; rolling back", cause)
	errs := []error{cause}
	conditions := envcache.Conditions(v1alpha1.ConditionTerminated, "v1alpha1.CreateFailed", cause.Error())
	if err := p.teardown(ctx, st); err != nil {
		rollbackErr := fmt.Errorf("rollback: %w", err)
		errs = append(errs, rollbackErr)
		conditions = envcache.Conditions(v1alpha1.ConditionDegraded, "v1alpha1.RollbackFailed", rollbackErr.Error())
	}
	if err := p.writeCache(st, conditions); err != nil {
		errs = append(errs, fmt.Errorf("record rollback in cache: %w", err))
	}
	return errors.Join(errs...)
}

// teardown deletes what st records through pkg/cleanup, with the provider's
// clients, sleep, waiter delay and clock. The clients must exist.
func (p *Provider) teardown(ctx context.Context, st *v1alpha1.EKSStatus) error {
	//nolint:contextcheck // cleanup.New (pkg/cleanup) is a top-level initializer with no ctx parameter by design; with every client passed it loads no config.
	c, err := cleanup.New(p.log, p.region,
		cleanup.WithEC2Client(p.ec2),
		cleanup.WithELBv2Client(p.elbv2),
		cleanup.WithEKSClient(p.eks),
		cleanup.WithIAMClient(p.iam),
		cleanup.WithELBClient(p.elb),
		cleanup.WithSleep(func(ctx context.Context, d time.Duration) error {
			p.sleep(d)
			return ctx.Err()
		}),
		cleanup.WithEKSWaiterDelay(p.waiterDelay),
		cleanup.WithClock(p.now),
	)
	if err != nil {
		return fmt.Errorf("build cleaner: %w", err)
	}
	return c.TeardownEKS(ctx, st)
}

// checkpoint writes st to the cache file, Progressing, right after a create
// call has recorded in st what it created, which created names as
// "<kind> <id>". A create killed before its step ends (a cancelled CI job,
// Ctrl-C) runs no rollback, and Delete then finds by this cache everything
// created so far. It returns "write cache after creating <created>: <err>".
func (p *Provider) checkpoint(st *v1alpha1.EKSStatus, created string) error {
	if err := p.writeCache(st, envcache.Conditions(v1alpha1.ConditionProgressing,
		"v1alpha1.Creating", created+" created")); err != nil {
		return fmt.Errorf("write cache after creating %s: %w", created, err)
	}
	return nil
}

// writeCache writes the environment with st as status.eks and conditions to
// the cache file.
func (p *Provider) writeCache(st *v1alpha1.EKSStatus, conditions []metav1.Condition) error {
	env := p.env.DeepCopy()
	env.Status.EKS = st.DeepCopy()
	env.Status.Conditions = conditions
	return envcache.Write(env, p.cacheFile)
}
