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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	internalaws "github.com/NVIDIA/holodeck/internal/aws"
)

// FakeSTS is an in-memory implementation of internalaws.STSClient. Its
// caller belongs to the store's account.
type FakeSTS struct {
	store *Store
}

var _ internalaws.STSClient = (*FakeSTS)(nil)

// SetAccount sets the account ID GetCallerIdentity reports; the default is
// 123456789012.
func (s *Store) SetAccount(account string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.account = account
}

// GetCallerIdentity reports a fake role session in the store's account.
func (f *FakeSTS) GetCallerIdentity(ctx context.Context, params *sts.GetCallerIdentityInput, optFns ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.record("GetCallerIdentity", params)
	if err := f.store.failure("GetCallerIdentity"); err != nil {
		return nil, err
	}
	return &sts.GetCallerIdentityOutput{
		Account: aws.String(f.store.account),
		Arn:     aws.String("arn:aws:sts::" + f.store.account + ":assumed-role/holodeck-ci/fake"),
		UserId:  aws.String("AROAFAKE:fake"),
	}, nil
}
