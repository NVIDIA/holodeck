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
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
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
// the account lookup fails -> those rows RED; accept an empty account from
// GetCallerIdentity -> "the account lookup returns no account" RED.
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

			t.Run("the account lookup returns no account", func(t *testing.T) {
				t.Setenv("AWS_REGION", "")
				f := awsfake.New()
				f.Store.SetAccount("")
				cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

				err := c.create(newDeleteTestProvider(t, f, c.env(), cacheFile))

				want := "create aws environment: get caller identity: the response has no account"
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

// TestCreateRecordsTheProfileRegion: for an environment that names no
// region, with AWS_REGION unset, the provider acts in the region of the AWS
// profile, and Create records that region, the one its clients use.
//
// Mutation: keep the region of the environment ("") instead of the region
// the SDK resolved -> RED.
func TestCreateRecordsTheProfileRegion(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(config, []byte("[default]\nregion = ap-south-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	f := awsfake.New()
	f.Store.SetAccount(testAccount)
	env := singleNodeEnv("profile-region-test")
	env.Spec.Region = ""
	cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

	// Without an STS client New loads the SDK configuration, as it does for
	// holodeck create; the fake then stands in for STS.
	p, err := New(mockLogger(), env, cacheFile,
		WithEC2Client(f.EC2),
		WithSSMClient(f.SSM),
		WithELBv2Client(f.ELBv2),
		WithSleep(func(time.Duration) {}),
		WithCallerCIDR(func() (string, error) { return testCallerCIDR, nil }))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.sts = f.STS

	if err := p.Create(); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := cacheProps(t, cacheFile)[regionProp]; got != "ap-south-1" {
		t.Errorf("cache file records region %q, want ap-south-1, the region of the profile", got)
	}
}

// TestDeleteAfterAFailedCreate: a create that fails after it recorded the
// region and account keeps both in the cache file through its rollback,
// with every resource the rollback left, so holodeck delete then removes
// them, and the cache file, instead of taking it for a cache file from an
// earlier holodeck or reporting success over a live resource. The rollback
// leaves nothing unless one of its requests is denied.
//
// Mutations: write the cache file from the rollback without the region and
// account -> every row RED; write it from the security group ID alone ->
// the rows with a denied request RED.
func TestDeleteAfterAFailedCreate(t *testing.T) {
	for _, tc := range []struct {
		method string
		// denied is the request of the rollback that is denied every time.
		denied string
	}{
		{method: "CreateVpc"},
		{method: "CreateSubnet"},
		{method: "CreateInternetGateway"},
		{method: "CreateRouteTable"},
		{method: "CreateSecurityGroup"},
		{method: "RunInstances"},
		{method: "RunInstances", denied: "DeleteRouteTable"},
		{method: "CreateTags", denied: "TerminateInstances"},
		{method: "ModifyNetworkInterfaceAttribute", denied: "DeleteSecurityGroup"},
	} {
		name := tc.method + " fails"
		if tc.denied != "" {
			name += ", " + tc.denied + " denied"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("AWS_REGION", "")
			f := awsfake.New()
			f.Store.SetAccount(testAccount)
			f.Store.StrictDependencies()
			f.Store.StrictSecurityGroups()
			unauthorized := errors.New("UnauthorizedOperation: you are not authorized to perform this operation")
			f.Store.FailNext(tc.method, unauthorized)
			if tc.denied != "" {
				for range maxRetries {
					f.Store.FailNext(tc.denied, unauthorized)
				}
			}
			cacheFile := filepath.Join(t.TempDir(), "cache.yaml")

			if err := newDeleteTestProvider(t, f, singleNodeEnv("failed-create"), cacheFile).Create(); err == nil {
				t.Fatalf("Create error = nil, want the %s failure", tc.method)
			}
			if left := liveResources(f); (tc.denied != "") != (len(left) > 0) {
				t.Fatalf("the rollback left %q", left)
			}
			props := cacheProps(t, cacheFile)
			if props[regionProp] != "us-west-2" || props[accountProp] != testAccount {
				t.Errorf("after the failed create the cache file records region %q, account %q; want us-west-2, %s",
					props[regionProp], props[accountProp], testAccount)
			}
			if unrecorded := unrecordedResources(f, props); len(unrecorded) > 0 {
				t.Errorf("after the failed create the cache file does not record %q, which the rollback left", unrecorded)
			}

			if err := newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile).Delete(); err != nil {
				t.Fatalf("Delete after the failed create: %v", err)
			}
			assertLive(t, f, nil, "resources left after the failed create and the delete")
			if !hasTerminatedCondition(readCache(t, cacheFile)) {
				t.Errorf("the cache file does not record the environment as terminated")
			}
		})
	}
}

// unrecordedResources lists the live resources in the fake, as
// liveResources names them, that no cache property in props records. A
// network interface counts as recorded when the instance that lists it is:
// terminating the instance removes it.
func unrecordedResources(f *awsfake.Fake, props map[string]string) []string {
	recorded := map[string]bool{}
	for _, v := range props {
		if v != "" {
			recorded[v] = true
		}
	}
	instanceOf := map[string]string{}
	for id, inst := range f.Store.Instances {
		for _, ni := range inst.NetworkInterfaces {
			instanceOf[aws.ToString(ni.NetworkInterfaceId)] = id
		}
	}
	var out []string
	for _, r := range liveResources(f) {
		id := strings.Fields(r)[1]
		if inst, ok := instanceOf[id]; ok {
			id = inst
		}
		if !recorded[id] {
			out = append(out, r)
		}
	}
	return out
}

// editCache rewrites a cache file with edit applied to the environment it
// records.
func editCache(t *testing.T, cacheFile string, edit func(env *v1alpha1.Environment)) {
	t.Helper()
	env := readCache(t, cacheFile)
	edit(&env)
	if err := update(&env, cacheFile); err != nil {
		t.Fatalf("write cache %s: %v", cacheFile, err)
	}
}

// dropCacheProps removes status properties from a cache file, as a cache
// file an earlier holodeck wrote lacks them.
func dropCacheProps(t *testing.T, cacheFile string, names ...string) {
	t.Helper()
	editCache(t, cacheFile, func(env *v1alpha1.Environment) {
		env.Status.Properties = slices.DeleteFunc(env.Status.Properties, func(p v1alpha1.Properties) bool {
			return slices.Contains(names, p.Name)
		})
	})
}

// legacyRefusal is the error Delete returns when none of the resources a
// cache file records exists in region of account and the cache file lacks
// the region or the account the environment was created in. "<cache file>"
// stands for the path of the cache file.
func legacyRefusal(region, account string) string {
	return "none of the resources the cache file records exist in region " + region + " of account " + account +
		", and the cache file does not record the region and account the environment was created in: " +
		"if it was created in another region or account, rerun with AWS_REGION set to its region and credentials of its account; " +
		"if its resources were already deleted, remove the cache file <cache file>"
}

// TestDeleteActsOnlyInTheRecordedRegionAndAccount: Delete refuses, before
// any request that changes a resource and without touching the cache file,
// a provider that acts in another region than the cache file records or
// whose credentials belong to another account, or whose account it cannot
// learn. A cache file that lacks the region or the account, from an earlier
// holodeck, whose resources are all missing is kept, with an error that
// names the region and account checked: they may live in another region.
// When Delete finds one of its resources, it records the region and account
// first, so a retry still deletes there once all of them are gone. Each
// environment is created in the fake for us-west-2 and account
// testAccount; an empty fake stands for a region where its resources do not
// exist.
//
// Mutations: drop the region check -> "AWS_REGION names another region"
// RED; drop the account comparison -> "credentials of another account" and
// "a retry after a refused delete" RED; delete when the account lookup
// fails -> "the account lookup fails" RED; report success for a cache file
// that lacks the region or account and whose resources are all missing ->
// the rows "every resource missing", "only the account", "only the region"
// RED; apply that rule to every cache file -> "resources already deleted"
// RED; leave instances or the load balancer out of what the cache file
// records -> the "only an instance" or "only a load balancer" row RED;
// skip the record of a found environment, or delete when it fails -> the
// rows "resources found" and "a retry after a failed delete" RED; skip it
// when the cache file records the region or the account -> the rows "only
// the account, resources found" and "only the region, resources found"
// RED.
func TestDeleteActsOnlyInTheRecordedRegionAndAccount(t *testing.T) {
	const name = "target-test"
	dropTarget := func(t *testing.T, cacheFile string) { dropCacheProps(t, cacheFile, regionProp, accountProp) }
	deleteFromCache := func(t *testing.T, f *awsfake.Fake, cacheFile string) error {
		return newDeleteTestProvider(t, f, readCache(t, cacheFile), cacheFile).Delete()
	}
	emptyFake := func(account string) *awsfake.Fake {
		f := awsfake.New()
		f.Store.SetAccount(account)
		return f
	}
	const stsTimeout = "RequestError: send request failed: dial tcp: i/o timeout"
	for _, tc := range []struct {
		name string
		// env returns the environment to create; nil means singleNodeEnv.
		env func(name string) v1alpha1.Environment
		// edit changes the cache file before the delete, as an earlier
		// holodeck or a user left it.
		edit func(t *testing.T, cacheFile string)
		// run deletes the environment of cacheFile, created in f, and
		// returns the fake the delete used and the error.
		run func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error)
		// wantErr is the error Delete must return, with "<cache file>" for
		// the path of the cache file; "" means nil.
		wantErr string
		// wantCalls, when not nil, lists every request the delete sends.
		wantCalls []string
	}{
		{
			name: "AWS_REGION names another region",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				t.Setenv("AWS_REGION", "eu-north-1")
				other := emptyFake(testAccount)
				return other, newDeleteTestProvider(t, other, singleNodeEnv(name), cacheFile).Delete()
			},
			wantErr:   "error verifying the region and account of the cache file: the cache file records region us-west-2, this provider acts in region eu-north-1; no resources were deleted",
			wantCalls: []string{},
		},
		{
			name: "AWS_REGION names another region, the provider built from the cache file",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				t.Setenv("AWS_REGION", "eu-north-1")
				return f, deleteFromCache(t, f, cacheFile)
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
			name: "the account lookup fails",
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				f.Store.FailNext("GetCallerIdentity", errors.New(stsTimeout))
				return f, newDeleteTestProvider(t, f, singleNodeEnv(name), cacheFile).Delete()
			},
			wantErr:   "error verifying the region and account of the cache file: get caller identity: " + stsTimeout,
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
				gone := emptyFake(testAccount)
				return gone, newDeleteTestProvider(t, gone, singleNodeEnv(name), cacheFile).Delete()
			},
		},
		{
			name: "a cache file without region and account, every resource missing",
			edit: dropTarget,
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				other := emptyFake(otherAccount)
				return other, deleteFromCache(t, other, cacheFile)
			},
			wantErr: legacyRefusal("us-west-2", otherAccount),
		},
		{
			name: "a cache file that records only the account, every resource missing",
			edit: func(t *testing.T, cacheFile string) { dropCacheProps(t, cacheFile, regionProp) },
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				t.Setenv("AWS_REGION", "eu-north-1")
				other := emptyFake(testAccount)
				return other, deleteFromCache(t, other, cacheFile)
			},
			wantErr: legacyRefusal("eu-north-1", testAccount),
		},
		{
			name: "a cache file that records only the region, every resource missing",
			edit: func(t *testing.T, cacheFile string) { dropCacheProps(t, cacheFile, accountProp) },
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				other := emptyFake(otherAccount)
				return other, deleteFromCache(t, other, cacheFile)
			},
			wantErr: legacyRefusal("us-west-2", otherAccount),
		},
		{
			name: "a cache file that records only an instance, which is missing",
			edit: func(t *testing.T, cacheFile string) {
				editCache(t, cacheFile, func(env *v1alpha1.Environment) {
					env.Status.Properties = slices.DeleteFunc(env.Status.Properties, func(p v1alpha1.Properties) bool {
						return p.Name != InstanceID
					})
				})
			},
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				other := emptyFake(otherAccount)
				return other, deleteFromCache(t, other, cacheFile)
			},
			wantErr: legacyRefusal("us-west-2", otherAccount),
		},
		{
			name: "a cache file that records only a load balancer, which is missing",
			env:  haClusterEnv,
			edit: func(t *testing.T, cacheFile string) {
				editCache(t, cacheFile, func(env *v1alpha1.Environment) {
					env.Status.Properties = nil
					env.Status.Cluster.Nodes = nil
				})
			},
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				other := emptyFake(otherAccount)
				return other, deleteFromCache(t, other, cacheFile)
			},
			wantErr: legacyRefusal("us-west-2", otherAccount),
		},
		{
			name: "a cache file without region and account, resources found",
			edit: dropTarget,
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				return f, deleteFromCache(t, f, cacheFile)
			},
		},
		{
			name: "a cache file that records only the account, resources found",
			edit: func(t *testing.T, cacheFile string) { dropCacheProps(t, cacheFile, regionProp) },
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				return f, deleteFromCache(t, f, cacheFile)
			},
		},
		{
			name: "a cache file that records only the region, resources found",
			edit: func(t *testing.T, cacheFile string) { dropCacheProps(t, cacheFile, accountProp) },
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				return f, deleteFromCache(t, f, cacheFile)
			},
		},
		{
			name: "a cache file without region and account, a retry after a failed delete",
			edit: dropTarget,
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				vpc := cacheProps(t, cacheFile)[VpcID]
				for range maxRetries {
					f.Store.FailNext("DeleteVpc", errors.New("DependencyViolation: the vpc has dependencies and cannot be deleted"))
				}
				if err := deleteFromCache(t, f, cacheFile); err == nil {
					t.Fatalf("first delete: error = nil, want the DeleteVpc failure")
				}
				// The VPC goes out of band: the retry finds none of the
				// resources the cache file records.
				if _, err := f.EC2.DeleteVpc(context.Background(), &ec2.DeleteVpcInput{VpcId: &vpc}); err != nil {
					t.Fatalf("delete VPC %s out of band: %v", vpc, err)
				}
				return f, deleteFromCache(t, f, cacheFile)
			},
		},
		{
			name: "a cache file without region and account, resources found, the account lookup fails",
			edit: dropTarget,
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				f.Store.FailNext("GetCallerIdentity", errors.New(stsTimeout))
				return f, deleteFromCache(t, f, cacheFile)
			},
			wantErr: "error recording the region and account of the resources found: get caller identity: " + stsTimeout + "; no resources were deleted",
		},
		{
			name: "a cache file without region and account, resources found, the cache file cannot be written",
			edit: func(t *testing.T, cacheFile string) {
				if os.Geteuid() == 0 {
					t.Skip("root writes to a read-only directory")
				}
				dropTarget(t, cacheFile)
				dir := filepath.Dir(cacheFile)
				if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // G302: a test dir that takes no new file
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: restores a test dir for t.TempDir removal
			},
			run: func(t *testing.T, f *awsfake.Fake, cacheFile string) (*awsfake.Fake, error) {
				return f, deleteFromCache(t, f, cacheFile)
			},
			wantErr: "error recording the region and account of the resources found: record region us-west-2 and account " + testAccount +
				" in the cache file: write env cache <cache file>: create temp file: permission denied; no resources were deleted",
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
			f := emptyFake(testAccount)
			env := singleNodeEnv(name)
			if tc.env != nil {
				env = tc.env(name)
			}
			cacheFile := createEnv(t, f, env)
			if tc.edit != nil {
				tc.edit(t, cacheFile)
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
				if props := cacheProps(t, cacheFile); props[regionProp] != "us-west-2" || props[accountProp] != testAccount {
					t.Errorf("after the delete the cache file records region %q, account %q; want us-west-2, %s",
						props[regionProp], props[accountProp], testAccount)
				}
				return
			}
			if want := strings.ReplaceAll(tc.wantErr, "<cache file>", cacheFile); err == nil || err.Error() != want {
				t.Errorf("Delete error = %v\nwant %q", err, want)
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
