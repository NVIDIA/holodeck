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
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
)

// The accounts the fake's caller belongs to in these tests, and the status
// properties that record the region and account of an environment.
const (
	testAccount  = "111122223333"
	otherAccount = "444455556666"

	regionProp  = "region"
	accountProp = "account-id"
)

// createRequests lists the requests in the fake's call log that make a
// resource.
func createRequests(f *awsfake.Fake) []string {
	var out []string
	for _, method := range f.Store.CallLog() {
		for _, prefix := range []string{"Create", "Run", "Allocate", "Attach", "Associate", "Authorize"} {
			if strings.HasPrefix(method, prefix) {
				out = append(out, method)
				break
			}
		}
	}
	return out
}

// TestCreateRecordsRegionAndAccount: Create and CreateCluster write the
// region the provider acts in and the account of its credentials to the
// cache file before they make any resource, and refuse to make one when
// they cannot. Delete acts only in that region and account.
//
// Mutations: skip the account lookup or the record -> the rows that check
// the cache file RED; keep creating when the record cannot be written or
// the account lookup fails -> those rows RED.
func TestCreateRecordsRegionAndAccount(t *testing.T) {
	creates := []struct {
		name   string
		env    func() v1alpha1.Environment
		create func(*Provider) error
	}{
		{"single node", func() v1alpha1.Environment { return singleNodeEnv("record-test") }, (*Provider).Create},
		{"HA cluster", func() v1alpha1.Environment { return haClusterEnv("record-test") }, (*Provider).Create},
		{"HA cluster through CreateCluster", func() v1alpha1.Environment { return haClusterEnv("record-test") }, (*Provider).CreateCluster},
	}
	for _, c := range creates {
		t.Run(c.name, func(t *testing.T) {
			t.Run("the region of the spec", func(t *testing.T) {
				t.Setenv("AWS_REGION", "")
				f := awsfake.New()
				f.Store.SetAccount(testAccount)
				cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

				if err := c.create(newDeleteTestProvider(t, f, c.env(), cacheFile)); err != nil {
					t.Fatalf("create: %v", err)
				}
				props := cacheProps(t, cacheFile)
				if props[regionProp] != "us-west-2" || props[accountProp] != testAccount {
					t.Errorf("cache file records region %q, account %q; want us-west-2, %s",
						props[regionProp], props[accountProp], testAccount)
				}
			})

			t.Run("AWS_REGION over the region of the spec", func(t *testing.T) {
				t.Setenv("AWS_REGION", "us-west-2")
				f := awsfake.New()
				f.Store.SetAccount(testAccount)
				env := c.env()
				if env.Spec.Cluster != nil {
					env.Spec.Cluster.Region = "eu-north-1"
				} else {
					env.Spec.Region = "eu-north-1"
				}
				cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

				if err := c.create(newDeleteTestProvider(t, f, env, cacheFile)); err != nil {
					t.Fatalf("create: %v", err)
				}
				if got := cacheProps(t, cacheFile)[regionProp]; got != "us-west-2" {
					t.Errorf("cache file records region %q, want us-west-2, the region of AWS_REGION", got)
				}
			})

			t.Run("the account lookup fails", func(t *testing.T) {
				t.Setenv("AWS_REGION", "")
				f := awsfake.New()
				f.Store.FailNext("GetCallerIdentity", errors.New("ExpiredToken: the security token included in the request is expired"))
				cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

				err := c.create(newDeleteTestProvider(t, f, c.env(), cacheFile))

				want := "create aws environment: get caller identity: ExpiredToken: the security token included in the request is expired"
				if err == nil || err.Error() != want {
					t.Errorf("create error = %v, want %q", err, want)
				}
				if reqs := createRequests(f); len(reqs) != 0 {
					t.Errorf("create made %q, want no request that makes a resource", reqs)
				}
			})

			t.Run("the cache file cannot be written", func(t *testing.T) {
				t.Setenv("AWS_REGION", "")
				f := awsfake.New()
				f.Store.SetAccount(testAccount)
				// The cache file's directory is a regular file.
				blocker := filepath.Join(t.TempDir(), "blocker")
				if err := os.WriteFile(blocker, nil, 0o600); err != nil {
					t.Fatal(err)
				}

				err := c.create(newDeleteTestProvider(t, f, c.env(), filepath.Join(blocker, "cache.yaml")))

				if err == nil || !strings.HasPrefix(err.Error(), "create aws environment: record region us-west-2 and account "+testAccount+" in the cache file: ") {
					t.Errorf("create error = %v, want the record of region and account to fail", err)
				}
				if reqs := createRequests(f); len(reqs) != 0 {
					t.Errorf("create made %q, want no request that makes a resource", reqs)
				}
			})
		})
	}
}

// TestNewActsInTheRecordedRegion: a provider built for an environment read
// from a cache file, as holodeck delete builds it, acts in the region the
// cache file records, not in AWS_REGION. Without a recorded region,
// AWS_REGION still comes first.
//
// Mutation: ignore the recorded region in Region -> the first row RED.
func TestNewActsInTheRecordedRegion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded string
		want     string
	}{
		{"the cache file records a region", "us-west-2", "us-west-2"},
		{"the cache file records none", "", "eu-north-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", "eu-north-1")
			env := singleNodeEnv("region-test")
			env.Spec.Region = "ap-south-1"
			env.Status.Properties = []v1alpha1.Properties{{Name: VpcID, Value: "vpc-0123"}}
			if tc.recorded != "" {
				env.Status.Properties = append(env.Status.Properties, v1alpha1.Properties{Name: regionProp, Value: tc.recorded})
			}

			p, err := New(mockLogger(), env, filepath.Join(t.TempDir(), "cache.yaml"))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			regions := map[string]string{}
			if c, ok := p.ec2.(*ec2.Client); ok {
				regions["ec2"] = c.Options().Region
			}
			if c, ok := p.ssm.(*ssm.Client); ok {
				regions["ssm"] = c.Options().Region
			}
			if c, ok := p.elbv2.(*elasticloadbalancingv2.Client); ok {
				regions["elbv2"] = c.Options().Region
			}
			if c, ok := p.sts.(*sts.Client); ok {
				regions["sts"] = c.Options().Region
			}
			want := map[string]string{"ec2": tc.want, "ssm": tc.want, "elbv2": tc.want, "sts": tc.want}
			for _, client := range []string{"ec2", "ssm", "elbv2", "sts"} {
				if regions[client] != want[client] {
					t.Errorf("%s client region = %q, want %q", client, regions[client], want[client])
				}
			}
		})
	}
}

// dropCacheProps removes status properties from a cache file, as a cache
// file an earlier holodeck wrote lacks them.
func dropCacheProps(t *testing.T, cacheFile string, names ...string) {
	t.Helper()
	env := readCache(t, cacheFile)
	env.Status.Properties = slices.DeleteFunc(env.Status.Properties, func(p v1alpha1.Properties) bool {
		return slices.Contains(names, p.Name)
	})
	if err := update(&env, cacheFile); err != nil {
		t.Fatalf("write cache %s: %v", cacheFile, err)
	}
}

// TestDeleteActsOnlyInTheRecordedRegionAndAccount: Delete refuses, before
// any request that changes a resource and without touching the cache file,
// a provider that acts in another region than the cache file records or
// whose credentials belong to another account. A cache file that records
// neither, from an earlier holodeck, whose resources are all missing is
// kept, with an error that names the region and account checked: they may
// live in another region. Each environment is created in the fake for
// us-west-2 and account testAccount; an empty fake stands for a region
// where its resources do not exist.
//
// Mutations: drop the region check -> "AWS_REGION names another region"
// RED; drop the account comparison -> "credentials of another account" and
// "a retry after a refused delete" RED; report success for a cache file
// without region and account whose resources are all missing -> its row
// RED; apply that rule to every cache file -> "resources already deleted"
// RED.
func TestDeleteActsOnlyInTheRecordedRegionAndAccount(t *testing.T) {
	const name = "target-test"
	for _, tc := range []struct {
		name string
		// legacy removes the region and account from the cache file first.
		legacy bool
		// run deletes the environment of cacheFile, created in f, and
		// returns the fake the delete used and the error.
		run func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error)
		// wantErr is the error Delete must return; "" means nil.
		wantErr string
		// wantCalls, when not nil, lists every request the delete sends.
		wantCalls []string
	}{
		{
			name: "AWS_REGION names another region",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				t.Setenv("AWS_REGION", "eu-north-1")
				other := awsfake.New()
				other.Store.SetAccount(testAccount)
				return other, newDeleteTestProvider(t, other, singleNodeEnv(name), cacheFile).Delete()
			},
			wantErr:   "error verifying the region and account of the cache file: the cache file records region us-west-2, this provider acts in region eu-north-1; no resources were deleted",
			wantCalls: []string{},
		},
		{
			name: "AWS_REGION names another region, the provider built from the cache file",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				t.Setenv("AWS_REGION", "eu-north-1")
				return f, newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile).Delete()
			},
		},
		{
			name: "credentials of another account",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				f.Store.SetAccount(otherAccount)
				return f, newDeleteTestProvider(t, f, singleNodeEnv(name), cacheFile).Delete()
			},
			wantErr:   "error verifying the region and account of the cache file: the cache file records account 111122223333 in region us-west-2, the credentials belong to account 444455556666; no resources were deleted",
			wantCalls: []string{"GetCallerIdentity"},
		},
		{
			name: "the recorded region and account",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				return f, newDeleteTestProvider(t, f, singleNodeEnv(name), cacheFile).Delete()
			},
		},
		{
			name: "resources already deleted in the recorded region and account",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				gone := awsfake.New()
				gone.Store.SetAccount(testAccount)
				return gone, newDeleteTestProvider(t, gone, singleNodeEnv(name), cacheFile).Delete()
			},
		},
		{
			name:   "a cache file without region and account, every resource missing",
			legacy: true,
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				other := awsfake.New()
				other.Store.SetAccount(otherAccount)
				return other, newDeleteTestProvider(t, other, readCache(t, cacheFile), cacheFile).Delete()
			},
			wantErr: "none of the resources the cache file records exist in region us-west-2 of account 444455556666, and the cache file records no region or account: rerun with AWS_REGION set to the region the environment was created in, and credentials of its account",
		},
		{
			name:   "a cache file without region and account, resources found",
			legacy: true,
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				return f, newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile).Delete()
			},
		},
		{
			name: "a retry after a refused delete",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				f.Store.SetAccount(otherAccount)
				if err := newDeleteTestProvider(t, f, singleNodeEnv(name), cacheFile).Delete(); err == nil {
					t.Errorf("delete with credentials of another account: error = nil, want a refusal")
				}
				f.Store.SetAccount(testAccount)
				return f, newDeleteTestProvider(t, f, singleNodeEnv(name), cacheFile).Delete()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", "")
			f := awsfake.New()
			f.Store.SetAccount(testAccount)
			cacheFile := createEnv(t, f, singleNodeEnv(name))
			if tc.legacy {
				dropCacheProps(t, cacheFile, regionProp, accountProp)
			}
			live := liveResources(f)
			before, err := os.ReadFile(cacheFile) //nolint:gosec // a file in t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			mark := f.Store.CallCount()

			used, err := tc.run(t, f, cacheFile)

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Delete error = %v, want nil", err)
				}
				assertLive(t, used, nil, "resources left after the delete")
				if !hasTerminatedCondition(readCache(t, cacheFile)) {
					t.Errorf("the cache file does not record the environment as terminated")
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Errorf("Delete error = %v\nwant %q", err, tc.wantErr)
			}
			usedMark := 0
			if used == f {
				usedMark = mark
			}
			if reqs := requestsSince(used, usedMark); len(reqs) != 0 {
				t.Errorf("the delete sent %q, want no request that changes a resource", reqs)
			}
			if calls := used.Store.CallLog()[usedMark:]; tc.wantCalls != nil && !slices.Equal(calls, tc.wantCalls) {
				t.Errorf("the delete sent %q, want %q", calls, tc.wantCalls)
			}
			assertLive(t, f, live, "resources after a refused delete")
			after, err := os.ReadFile(cacheFile) //nolint:gosec // a file in t.TempDir
			if err != nil {
				t.Fatalf("the refused delete removed the cache file: %v", err)
			}
			if !bytes.Equal(after, before) {
				t.Errorf("the refused delete changed the cache file")
			}
			if hasTerminatedCondition(readCache(t, cacheFile)) {
				t.Errorf("the refused delete recorded the environment as terminated")
			}
		})
	}
}

// hasTerminatedCondition reports whether env records the Terminated
// condition as true.
func hasTerminatedCondition(env v1alpha1.Environment) bool {
	for _, c := range env.Status.Conditions {
		if c.Type == v1alpha1.ConditionTerminated {
			return c.Status == "True"
		}
	}
	return false
}
