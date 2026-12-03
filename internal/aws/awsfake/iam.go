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
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// FakeIAM is a stateful in-memory implementation of internalaws.IAMClient,
// covering roles and their managed-policy attachments.
type FakeIAM struct {
	store *Store
}

var _ internalaws.IAMClient = (*FakeIAM)(nil)

func roleARN(path, name string) string {
	return fmt.Sprintf("arn:aws:iam::%s:role%s%s", fakeAccount, path, name)
}

func roleNotFound(name string) error {
	return &iamtypes.NoSuchEntityException{
		Message: aws.String(fmt.Sprintf("The role with name %s cannot be found.", name)),
	}
}

// putRole stores a new role. Callers must hold mu.
func (s *Store) putRole(name, path, assumeRolePolicy string, tags []iamtypes.Tag) *iamtypes.Role {
	if path == "" {
		path = "/"
	}
	r := &iamtypes.Role{
		RoleName:                 aws.String(name),
		Path:                     aws.String(path),
		Arn:                      aws.String(roleARN(path, name)),
		RoleId:                   aws.String(s.nextID("AROA")),
		AssumeRolePolicyDocument: aws.String(assumeRolePolicy),
		CreateDate:               aws.Time(s.now()),
		Tags:                     tags,
	}
	s.Roles[name] = r
	return r
}

func (f *FakeIAM) CreateRole(ctx context.Context, params *iam.CreateRoleInput, optFns ...func(*iam.Options)) (*iam.CreateRoleOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("CreateRole", params)
	if err := f.store.failure("CreateRole"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.RoleName)
	if _, ok := f.store.Roles[name]; ok {
		return nil, &iamtypes.EntityAlreadyExistsException{
			Message: aws.String(fmt.Sprintf("Role with name %s already exists.", name)),
		}
	}
	r := f.store.putRole(name, aws.ToString(params.Path), aws.ToString(params.AssumeRolePolicyDocument), params.Tags)
	r.Description = params.Description
	out := *r
	return &iam.CreateRoleOutput{Role: &out}, nil
}

// GetRole returns the role with its tags.
func (f *FakeIAM) GetRole(ctx context.Context, params *iam.GetRoleInput, optFns ...func(*iam.Options)) (*iam.GetRoleOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("GetRole", params)
	if err := f.store.failure("GetRole"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.RoleName)
	r, ok := f.store.Roles[name]
	if !ok {
		return nil, roleNotFound(name)
	}
	out := *r
	out.Tags = slices.Clone(r.Tags)
	return &iam.GetRoleOutput{Role: &out}, nil
}

// ListRoles returns the roles whose path starts with PathPrefix (default
// "/"), sorted by name, in one page. Like the real API it omits Tags; callers
// read them with GetRole.
func (f *FakeIAM) ListRoles(ctx context.Context, params *iam.ListRolesInput, optFns ...func(*iam.Options)) (*iam.ListRolesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ListRoles", params)
	if err := f.store.failure("ListRoles"); err != nil {
		return nil, err
	}
	prefix := aws.ToString(params.PathPrefix)
	if prefix == "" {
		prefix = "/"
	}
	var roles []iamtypes.Role
	for _, name := range slices.Sorted(maps.Keys(f.store.Roles)) {
		r := *f.store.Roles[name]
		if strings.HasPrefix(aws.ToString(r.Path), prefix) {
			r.Tags = nil
			roles = append(roles, r)
		}
	}
	return &iam.ListRolesOutput{Roles: roles}, nil
}

// DeleteRole fails with DeleteConflictException while managed policies are
// attached, as the API does.
func (f *FakeIAM) DeleteRole(ctx context.Context, params *iam.DeleteRoleInput, optFns ...func(*iam.Options)) (*iam.DeleteRoleOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DeleteRole", params)
	if err := f.store.failure("DeleteRole"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.RoleName)
	if _, ok := f.store.Roles[name]; !ok {
		return nil, roleNotFound(name)
	}
	if len(f.store.AttachedPolicies[name]) > 0 {
		return nil, &iamtypes.DeleteConflictException{
			Message: aws.String("Cannot delete entity, must detach all policies first."),
		}
	}
	delete(f.store.Roles, name)
	delete(f.store.AttachedPolicies, name)
	return &iam.DeleteRoleOutput{}, nil
}

// AttachRolePolicy attaches a managed policy; attaching it again is a no-op.
func (f *FakeIAM) AttachRolePolicy(ctx context.Context, params *iam.AttachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.AttachRolePolicyOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("AttachRolePolicy", params)
	if err := f.store.failure("AttachRolePolicy"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.RoleName)
	if _, ok := f.store.Roles[name]; !ok {
		return nil, roleNotFound(name)
	}
	arn := aws.ToString(params.PolicyArn)
	if !slices.Contains(f.store.AttachedPolicies[name], arn) {
		f.store.AttachedPolicies[name] = append(f.store.AttachedPolicies[name], arn)
	}
	return &iam.AttachRolePolicyOutput{}, nil
}

// ListAttachedRolePolicies returns the attached policies in attach order, in
// one page.
func (f *FakeIAM) ListAttachedRolePolicies(ctx context.Context, params *iam.ListAttachedRolePoliciesInput, optFns ...func(*iam.Options)) (*iam.ListAttachedRolePoliciesOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("ListAttachedRolePolicies", params)
	if err := f.store.failure("ListAttachedRolePolicies"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.RoleName)
	if _, ok := f.store.Roles[name]; !ok {
		return nil, roleNotFound(name)
	}
	var policies []iamtypes.AttachedPolicy
	for _, arn := range f.store.AttachedPolicies[name] {
		policies = append(policies, iamtypes.AttachedPolicy{
			PolicyArn:  aws.String(arn),
			PolicyName: aws.String(arn[strings.LastIndex(arn, "/")+1:]),
		})
	}
	return &iam.ListAttachedRolePoliciesOutput{AttachedPolicies: policies}, nil
}

// DetachRolePolicy fails with NoSuchEntityException for a missing role or a
// policy that is not attached.
func (f *FakeIAM) DetachRolePolicy(ctx context.Context, params *iam.DetachRolePolicyInput, optFns ...func(*iam.Options)) (*iam.DetachRolePolicyOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("DetachRolePolicy", params)
	if err := f.store.failure("DetachRolePolicy"); err != nil {
		return nil, err
	}
	name := aws.ToString(params.RoleName)
	if _, ok := f.store.Roles[name]; !ok {
		return nil, roleNotFound(name)
	}
	arn := aws.ToString(params.PolicyArn)
	attached := f.store.AttachedPolicies[name]
	i := slices.Index(attached, arn)
	if i < 0 {
		return nil, &iamtypes.NoSuchEntityException{
			Message: aws.String(fmt.Sprintf("Policy %s was not found.", arn)),
		}
	}
	f.store.AttachedPolicies[name] = slices.Delete(attached, i, i+1)
	return &iam.DetachRolePolicyOutput{}, nil
}
