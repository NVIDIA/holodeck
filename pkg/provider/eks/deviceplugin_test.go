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
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// The API paths of the upstream DaemonSet in kube-system.
const (
	daemonSetsPath = "/apis/apps/v1/namespaces/kube-system/daemonsets"
	daemonSetPath  = daemonSetsPath + "/nvidia-device-plugin-daemonset"
)

// dsCounts is what a GET of the DaemonSet reports.
type dsCounts struct{ desired, ready int }

// recordedPost is one POST that reached a fakeKubeAPI.
type recordedPost struct {
	auth, contentType string
	body              []byte
}

// fakeKubeAPI is a TLS Kubernetes API server that answers the device
// plugin's DaemonSet POST and GETs and records what reaches it. Its
// configuration is set before it starts; it is safe for concurrent use.
type fakeKubeAPI struct {
	srv *httptest.Server

	// postStatus and postBody are the POST's answer (201 by default).
	postStatus int
	postBody   string
	// counts are what the GETs report, in order; the last one repeats.
	counts []dsCounts
	// getFailStatus, when set, answers every GET after the first
	// failGETsAfter with that status and the body "boom".
	getFailStatus int
	failGETsAfter int
	// getBody, when set, is every GET's body instead of counts.
	getBody string

	mu       sync.Mutex
	requests int
	posts    []recordedPost
	getAuths []string
}

// newFakeKubeAPI starts a fakeKubeAPI configured by opts. Without opts the
// POST answers 201 and every GET reports 1 of 1 pods ready.
func newFakeKubeAPI(t *testing.T, opts ...func(*fakeKubeAPI)) *fakeKubeAPI {
	t.Helper()
	a := &fakeKubeAPI{postStatus: http.StatusCreated, counts: []dsCounts{{1, 1}}}
	for _, opt := range opts {
		opt(a)
	}
	a.srv = httptest.NewTLSServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeKubeAPI) serve(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests++
	switch {
	case r.Method == http.MethodPost && r.URL.Path == daemonSetsPath:
		a.posts = append(a.posts, recordedPost{
			auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type"), body: body,
		})
		w.WriteHeader(a.postStatus)
		_, _ = io.WriteString(w, a.postBody) //nolint:errcheck // the client reads what it gets
	case r.Method == http.MethodGet && r.URL.Path == daemonSetPath:
		a.getAuths = append(a.getAuths, r.Header.Get("Authorization"))
		gets := len(a.getAuths)
		switch {
		case a.getFailStatus != 0 && gets > a.failGETsAfter:
			http.Error(w, "boom", a.getFailStatus)
		case a.getBody != "":
			_, _ = io.WriteString(w, a.getBody) //nolint:errcheck // the client reads what it gets
		default:
			c := a.counts[min(gets, len(a.counts))-1]
			_, _ = fmt.Fprintf(w, `{"kind":"DaemonSet","status":{"desiredNumberScheduled":%d,"numberReady":%d}}`, //nolint:errcheck // the client reads what it gets
				c.desired, c.ready)
		}
	default:
		http.NotFound(w, r)
	}
}

// recorded returns the number of requests, the POSTs and the Authorization
// header of each GET.
func (a *fakeKubeAPI) recorded() (requests int, posts []recordedPost, getAuths []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests, append([]recordedPost(nil), a.posts...), append([]string(nil), a.getAuths...)
}

// caData returns the base64 PEM of cert, as DescribeCluster reports a CA.
func caData(cert *x509.Certificate) string {
	return base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

// seed makes a the API endpoint, with its own certificate as the CA, of the
// next cluster f creates.
func (a *fakeKubeAPI) seed(f *awsfake.Fake) {
	f.Store.SeedNextClusterEndpoint(a.srv.URL, caData(a.srv.Certificate()))
}

// otherCA returns a self-signed CA certificate that did not sign the
// certificate of any httptest server.
func otherCA(t *testing.T) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(7),
		Subject:               pkix.Name{CommonName: "holodeck test other CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

// gpuEnv is the test environment with one g4dn.xlarge node group, which
// gets the NVIDIA AMI.
func gpuEnv() *v1alpha1.Environment {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1}}
	return env
}

// lockedBuffer is a bytes.Buffer safe for concurrent writers.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// countingTokenSource returns testToken and records the cluster of each
// call.
type countingTokenSource struct {
	mu       sync.Mutex
	clusters []string
}

func (c *countingTokenSource) token(_ context.Context, cluster string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clusters = append(c.clusters, cluster)
	return testToken, nil
}

func (c *countingTokenSource) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.clusters...)
}

// postedDaemonSet is the part of the posted DaemonSet the tests check.
type postedDaemonSet struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec struct {
		Template struct {
			Spec struct {
				NodeSelector      map[string]string `json:"nodeSelector"`
				PriorityClassName string            `json:"priorityClassName"`
				Containers        []struct {
					Image string `json:"image"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

// TestInstallDevicePlugin: on a cluster with an NVIDIA node group, Create
// posts the pinned upstream DaemonSet, restricted to DevicePluginLabel
// nodes, to the cluster's API with the EKS token for that cluster, over TLS
// verified against the cluster's CA, waits until every scheduled pod is
// ready, and logs neither the token nor a presigned URL.
// Mutations: skip the readiness poll -> GETs 0 -> RED; drop the nodeSelector
// -> RED; keep the tag-only image -> RED; log the request -> RED; send the
// token on the POST only -> RED; drop the Content-Type -> RED.
func TestInstallDevicePlugin(t *testing.T) {
	api := newFakeKubeAPI(t, func(a *fakeKubeAPI) { a.counts = []dsCounts{{1, 0}, {1, 1}} })
	f := awsfake.New()
	api.seed(f)
	var out lockedBuffer
	log := logger.NewLogger()
	log.Out = &out
	log.SetVerbosity(logger.VerbosityDebug)
	tokens := &countingTokenSource{}
	cache := filepath.Join(t.TempDir(), "cache.yaml")
	p, err := New(log, *gpuEnv(), cache, append(testOptions(f), WithTokenSource(tokens.token))...)
	require.NoError(t, err)

	require.NoError(t, p.Create())
	_, posts, getAuths := api.recorded()
	require.Len(t, posts, 1)
	require.Equal(t, "Bearer k8s-aws-v1.fake", posts[0].auth)
	require.Equal(t, "application/json", posts[0].contentType)
	var ds postedDaemonSet
	require.NoError(t, json.Unmarshal(posts[0].body, &ds))
	require.Equal(t, "DaemonSet", ds.Kind)
	require.Equal(t, "nvidia-device-plugin-daemonset", ds.Metadata.Name)
	require.Equal(t, "kube-system", ds.Metadata.Namespace)
	require.Equal(t, map[string]string{"holodeck.nvidia.com/nvidia-device-plugin": "true"}, ds.Spec.Template.Spec.NodeSelector)
	require.Equal(t, "system-node-critical", ds.Spec.Template.Spec.PriorityClassName)
	require.Len(t, ds.Spec.Template.Spec.Containers, 1)
	require.Equal(t, DevicePluginImage, ds.Spec.Template.Spec.Containers[0].Image)
	require.Regexp(t, `^nvcr\.io/nvidia/k8s-device-plugin:v0\.19\.3@sha256:[0-9a-f]{64}$`, DevicePluginImage)
	require.Equal(t, []string{"Bearer k8s-aws-v1.fake", "Bearer k8s-aws-v1.fake"}, getAuths)
	require.Equal(t, []string{"test-eks", "test-eks", "test-eks"}, tokens.calls())
	require.Equal(t, availableStates, conditionStates(readCache(t, cache).Status.Conditions))

	logged := out.String()
	// The buffer does hold the provider's log, so the checks below see it.
	require.Contains(t, logged, "NVIDIA device plugin "+DevicePluginVersion)
	require.NotContains(t, logged, "k8s-aws-v1.")
	require.NotContains(t, logged, "X-Amz-Signature")
}

// TestInstallDevicePluginConflictIsInstalled: a DaemonSet that already
// exists (409) counts as installed, and the readiness wait still runs.
// Mutation: treat 409 as a failure -> RED.
func TestInstallDevicePluginConflictIsInstalled(t *testing.T) {
	api := newFakeKubeAPI(t, func(a *fakeKubeAPI) {
		a.postStatus = http.StatusConflict
		a.postBody = `{"kind":"Status","reason":"AlreadyExists","code":409}`
	})
	f := awsfake.New()
	api.seed(f)
	p, cache := newTestProvider(t, gpuEnv(), f)

	require.NoError(t, p.Create())
	_, posts, getAuths := api.recorded()
	require.Len(t, posts, 1)
	require.Len(t, getAuths, 1)
	require.Equal(t, availableStates, conditionStates(readCache(t, cache).Status.Conditions))
}

// TestDevicePluginNotReadyUntilAllPodsAre: the wait polls again until a GET
// reports every scheduled pod ready. A DaemonSet the controller has not
// reconciled yet reports 0 of 0 pods, the usual first GET right after the
// POST; that is not ready. Nor is 1 of 2 ready pods (blind review of #961,
// finding 5). Each row is ready on its second GET.
// Mutation: `if desired > 0 && ready == desired {` -> `if ready == desired {`
// (0/0 counts as ready on the first poll) -> 1 GET -> the 0-of-0 row RED.
// Mutation: `ready == desired` -> `ready > 0` (one ready pod is enough) ->
// 1 GET -> the 1-of-2 row RED.
func TestDevicePluginNotReadyUntilAllPodsAre(t *testing.T) {
	tests := []struct {
		name   string
		counts []dsCounts
	}{
		{name: "0 of 0 scheduled, then 1 of 1", counts: []dsCounts{{0, 0}, {1, 1}}},
		{name: "1 of 2 ready, then 2 of 2", counts: []dsCounts{{2, 1}, {2, 2}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeKubeAPI(t, func(a *fakeKubeAPI) { a.counts = tc.counts })
			f := awsfake.New()
			api.seed(f)
			p, cache := newTestProvider(t, gpuEnv(), f)

			require.NoError(t, p.Create())
			_, _, getAuths := api.recorded()
			require.Len(t, getAuths, 2)
			require.Equal(t, availableStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// TestDevicePluginSkipped: no node group with an NVIDIA AMI, or
// devicePlugin.install false, means no request reaches the cluster's API
// and no token is made.
// Mutations: install whenever a GPU type exists -> the STANDARD row RED;
// ignore DevicePluginEnabled -> the install:false row RED.
func TestDevicePluginSkipped(t *testing.T) {
	cases := []struct {
		name string
		env  func() *v1alpha1.Environment
	}{
		{name: "cpu only", env: testutil.ValidEKSEnvironment},
		{name: "g4dn.xlarge with amiType STANDARD", env: func() *v1alpha1.Environment {
			env := gpuEnv()
			env.Spec.EKS.NodeGroups[0].AMIType = v1alpha1.EKSAMIAL2023X8664Standard
			return env
		}},
		{name: "g4dn.xlarge with the NVIDIA AMI and devicePlugin.install false", env: func() *v1alpha1.Environment {
			env := gpuEnv()
			env.Spec.EKS.DevicePlugin = &v1alpha1.EKSDevicePluginSpec{Install: aws.Bool(false)}
			return env
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeKubeAPI(t)
			f := awsfake.New()
			api.seed(f)
			tokens := &countingTokenSource{}
			p, cache := newTestProvider(t, tc.env(), f, WithTokenSource(tokens.token))

			require.NoError(t, p.Create())
			requests, _, _ := api.recorded()
			require.Zero(t, requests)
			require.Empty(t, tokens.calls())
			require.Equal(t, availableStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// TestDevicePluginDefaultOn: with devicePlugin omitted or empty, a node group
// with the NVIDIA AMI gets the device plugin. Mutation: default to false ->
// RED.
func TestDevicePluginDefaultOn(t *testing.T) {
	cases := []struct {
		name   string
		plugin *v1alpha1.EKSDevicePluginSpec
	}{
		{name: "devicePlugin omitted"},
		{name: "devicePlugin: {}", plugin: &v1alpha1.EKSDevicePluginSpec{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakeKubeAPI(t)
			f := awsfake.New()
			api.seed(f)
			env := gpuEnv()
			env.Spec.EKS.DevicePlugin = tc.plugin
			p, _ := newTestProvider(t, env, f)

			require.NoError(t, p.Create())
			_, posts, _ := api.recorded()
			require.Len(t, posts, 1)
		})
	}
}

// TestDevicePluginTimeoutRollsBack: a DaemonSet whose pods are not all ready
// after 10 minutes of polls every 10s fails the create, which rolls back.
// The GETs answer 500 after the 100th, past the deadline.
// Mutation: drop the deadline -> the loop runs into the 500s and fails with
// another message after 101 GETs -> RED.
func TestDevicePluginTimeoutRollsBack(t *testing.T) {
	api := newFakeKubeAPI(t, func(a *fakeKubeAPI) {
		a.counts = []dsCounts{{1, 0}}
		a.getFailStatus = http.StatusInternalServerError
		a.failGETsAfter = 100
	})
	f := awsfake.New()
	api.seed(f)
	clock := newStepClock()
	p, cache := newTestProvider(t, gpuEnv(), f, WithSleep(clock.sleep), WithClock(clock.now))

	require.EqualError(t, p.Create(), "create eks environment test-eks: install nvidia device plugin on cluster test-eks: "+
		"daemonset kube-system/nvidia-device-plugin-daemonset not ready after 10m0s (0/1 ready)")
	// A GET at 0s, 10s, ..., 600s.
	_, _, getAuths := api.recorded()
	require.Len(t, getAuths, 61)
	require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
	require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
}

// TestDevicePluginErrors: every call the install makes (the DescribeCluster
// for the endpoint and CA, the token, the POST, each GET) fails the create
// with its own wrapped error, and the create rolls back.
// Mutations: drop any one error check -> its row RED (ignoring the decode
// error reads 0/0 ready and ends at the deadline with another message);
// skip TLS verification (InsecureSkipVerify) -> the other-CA row RED.
func TestDevicePluginErrors(t *testing.T) {
	const prefix = "create eks environment test-eks: install nvidia device plugin on cluster test-eks: "
	cases := []struct {
		name  string
		api   func(a *fakeKubeAPI)
		seed  func(t *testing.T, f *awsfake.Fake, api *fakeKubeAPI)
		token TokenSource
		want  func(api *fakeKubeAPI) string
	}{
		{
			name: "DescribeCluster fails",
			seed: func(t *testing.T, f *awsfake.Fake, api *fakeKubeAPI) {
				api.seed(f)
				// The cluster is ACTIVE at once, so the waiter describes it
				// once; the next describe is the install's.
				f.Store.SeedEKSTransitions(0, 1)
				f.Store.FailNext("DescribeCluster", nil)
				f.Store.FailNext("DescribeCluster", errors.New("injected"))
			},
			want: func(*fakeKubeAPI) string { return prefix + "describe cluster test-eks: injected" },
		},
		{
			name: "the CA is not PEM",
			seed: func(t *testing.T, f *awsfake.Fake, api *fakeKubeAPI) {
				f.Store.SeedNextClusterEndpoint(api.srv.URL, base64.StdEncoding.EncodeToString([]byte("fake-ca")))
			},
			want: func(*fakeKubeAPI) string {
				return prefix + "certificate authority of cluster test-eks holds no PEM certificate"
			},
		},
		{
			name: "the CA did not sign the API server's certificate",
			seed: func(t *testing.T, f *awsfake.Fake, api *fakeKubeAPI) {
				f.Store.SeedNextClusterEndpoint(api.srv.URL, caData(otherCA(t)))
			},
			want: func(api *fakeKubeAPI) string {
				return prefix + "create daemonset kube-system/nvidia-device-plugin-daemonset: Post \"" + api.srv.URL +
					daemonSetsPath + "\": tls: failed to verify certificate: x509: certificate signed by unknown authority"
			},
		},
		{
			name:  "the token source fails",
			token: func(context.Context, string) (string, error) { return "", errors.New("injected") },
			want:  func(*fakeKubeAPI) string { return prefix + "get eks token: injected" },
		},
		{
			name: "the POST is refused",
			api: func(a *fakeKubeAPI) {
				a.postStatus = http.StatusForbidden
				a.postBody = "forbidden\n"
			},
			want: func(*fakeKubeAPI) string {
				return prefix + "create daemonset kube-system/nvidia-device-plugin-daemonset: 403 Forbidden: forbidden"
			},
		},
		{
			name: "a GET fails",
			api:  func(a *fakeKubeAPI) { a.getFailStatus = http.StatusInternalServerError },
			want: func(*fakeKubeAPI) string {
				return prefix + "get daemonset kube-system/nvidia-device-plugin-daemonset: 500 Internal Server Error: boom"
			},
		},
		{
			name: "a GET answers no JSON",
			api:  func(a *fakeKubeAPI) { a.getBody = "{" },
			want: func(*fakeKubeAPI) string {
				return prefix + "decode daemonset kube-system/nvidia-device-plugin-daemonset: unexpected end of JSON input"
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var opts []func(*fakeKubeAPI)
			if tc.api != nil {
				opts = append(opts, tc.api)
			}
			api := newFakeKubeAPI(t, opts...)
			f := awsfake.New()
			if tc.seed != nil {
				tc.seed(t, f, api)
			} else {
				api.seed(f)
			}
			// The step clock ends a wait that never sees the pods ready at
			// its deadline at once, instead of after 10 real minutes.
			clock := newStepClock()
			extra := []Option{WithSleep(clock.sleep), WithClock(clock.now)}
			if tc.token != nil {
				extra = append(extra, WithTokenSource(tc.token))
			}
			p, cache := newTestProvider(t, gpuEnv(), f, extra...)

			require.EqualError(t, p.Create(), tc.want(api))
			require.True(t, f.Store.Empty(), "left after the rollback: %v", f.Store.ResourceCounts())
			require.Equal(t, terminatedStates, conditionStates(readCache(t, cache).Status.Conditions))
		})
	}
}

// TestDevicePluginManifestMatchesUpstream: the embedded manifest is
// upstream deployments/static/nvidia-device-plugin.yml at tag v0.19.3
// (commit 570e776d6813cb9f3e9c8c105cf8d79989db6650) under a comment that
// records where it comes from, with one line changed: the image, pinned by
// digest to DevicePluginImage.
// Mutations: edit any other line of the manifest -> the sha256 RED; leave
// the tag-only image -> the pinned-line count RED.
func TestDevicePluginManifestMatchesUpstream(t *testing.T) {
	const upstreamSHA256 = "3b298ec5a81fb4289479ebee7955d287176cefa6ca977ea485c227e80e41dee5"
	start := bytes.Index(devicePluginManifest, []byte("# Copyright (c) 2019, NVIDIA CORPORATION."))
	require.Positive(t, start, "no provenance comment precedes the upstream file")
	for _, line := range strings.Split(strings.TrimSuffix(string(devicePluginManifest[:start]), "\n"), "\n") {
		require.True(t, strings.HasPrefix(line, "#"), "the provenance header has a non-comment line %q", line)
	}

	upstream := devicePluginManifest[start:]
	pinned := []byte("      - image: " + DevicePluginImage + "\n")
	require.Equal(t, 1, bytes.Count(upstream, pinned))
	upstream = bytes.Replace(upstream, pinned, []byte("      - image: nvcr.io/nvidia/k8s-device-plugin:v0.19.3\n"), 1)
	sum := sha256.Sum256(upstream)
	require.Equal(t, upstreamSHA256, hex.EncodeToString(sum[:]))
}
