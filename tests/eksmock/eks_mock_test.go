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

package eksmock

import (
	"context"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awseks "github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbv2types "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"
	"github.com/NVIDIA/holodeck/pkg/provider/envcache"
	"github.com/NVIDIA/holodeck/pkg/testutil"
)

const (
	// region is the region of testutil.ValidEKSEnvironment, the one the
	// fake seeds zones for.
	region = "us-west-2"
	// createErrPrefix starts every Create error for
	// testutil.ValidEKSEnvironment, whose name "test-eks" names the cluster.
	createErrPrefix = "create eks environment test-eks: "
	// fakeToken is the EKS token every provider here gets; the fake
	// Kubernetes API checks it.
	fakeToken = "k8s-aws-v1.fake" //nolint:gosec // G101: a fake token the fake Kubernetes API accepts
	// callerCIDR is the caller's public IP every provider here reports, so
	// no spec looks up the real one.
	callerCIDR = "203.0.113.7/32"

	// The API paths of the upstream device plugin DaemonSet in kube-system.
	daemonSetsPath = "/apis/apps/v1/namespaces/kube-system/daemonsets"
	daemonSetPath  = daemonSetsPath + "/nvidia-device-plugin-daemonset"
)

// newLogger returns a logger that writes to the Ginkgo writer.
func newLogger() *logger.FunLogger {
	log := logger.NewLogger()
	log.Out = GinkgoWriter
	return log
}

// newProvider returns an eks provider for env over every fake client of f,
// with a fixed EKS token, a no-op sleep, a 1ms waiter delay and callerCIDR,
// so it never builds a real AWS client, an STS token source or an IP
// lookup. It returns the path of the provider's cache file, which does not
// exist yet.
func newProvider(env *v1alpha1.Environment, f *awsfake.Fake) (*eks.Provider, string) {
	GinkgoHelper()
	cacheFile := filepath.Join(GinkgoT().TempDir(), "cache.yaml")
	p, err := eks.New(newLogger(), *env, cacheFile,
		eks.WithEKSClient(f.EKS),
		eks.WithIAMClient(f.IAM),
		eks.WithEC2Client(f.EC2),
		eks.WithELBv2Client(f.ELBv2),
		eks.WithELBClient(f.ELB),
		eks.WithServiceQuotasClient(f.ServiceQuotas),
		eks.WithTokenSource(func(context.Context, string) (string, error) { return fakeToken, nil }),
		eks.WithSleep(func(time.Duration) {}),
		eks.WithWaiterDelay(time.Millisecond),
		eks.WithCallerCIDR(func() (string, error) { return callerCIDR, nil }),
	)
	Expect(err).NotTo(HaveOccurred())
	return p, cacheFile
}

// twoGroupEnv is testutil.ValidEKSEnvironment with a CPU and a GPU node
// group, the environment of the pkg/provider/eks rollback test.
func twoGroupEnv() *v1alpha1.Environment {
	env := testutil.ValidEKSEnvironment()
	env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{
		{Name: "cpu", InstanceType: "t3.medium", Count: 1},
		{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1},
	}
	return env
}

// recordedStatus returns the status.eks the cache file records.
func recordedStatus(cacheFile string) *v1alpha1.EKSStatus {
	GinkgoHelper()
	env, err := envcache.Read(cacheFile)
	Expect(err).NotTo(HaveOccurred())
	Expect(env.Status.EKS).NotTo(BeNil(), "%s records no status.eks", cacheFile)
	return env.Status.EKS
}

// verifyTeardown runs the cleaner's leak check for st over every fake
// client of f.
func verifyTeardown(f *awsfake.Fake, st *v1alpha1.EKSStatus) error {
	GinkgoHelper()
	c, err := cleanup.New(newLogger(), region,
		cleanup.WithEC2Client(f.EC2),
		cleanup.WithELBv2Client(f.ELBv2),
		cleanup.WithEKSClient(f.EKS),
		cleanup.WithIAMClient(f.IAM),
		cleanup.WithELBClient(f.ELB),
	)
	Expect(err).NotTo(HaveOccurred())
	return c.VerifyEKSTeardown(context.Background(), st)
}

// seedServiceLoadBalancers adds to st's VPC what two Services of type
// LoadBalancer leave there: an NLB (the AWS Load Balancer Controller) and a
// Classic ELB (the in-tree AWS cloud provider's default).
func seedServiceLoadBalancers(f *awsfake.Fake, st *v1alpha1.EKSStatus) {
	GinkgoHelper()
	out, err := f.ELBv2.CreateLoadBalancer(context.Background(), &elasticloadbalancingv2.CreateLoadBalancerInput{
		Name: aws.String(st.ClusterName + "-nlb"), Subnets: st.SubnetIDs, Type: elbv2types.LoadBalancerTypeEnumNetwork,
	})
	Expect(err).NotTo(HaveOccurred())
	arn := aws.ToString(out.LoadBalancers[0].LoadBalancerArn)
	// The real API derives the VPC from the subnets; the fake leaves it unset.
	f.Store.LoadBalancers[arn].VpcId = aws.String(st.VpcID)
	f.Store.SeedClassicLoadBalancer(st.VpcID, st.ClusterName+"-classic")
}

// kubeconfigFile is the part of a kubeconfig file the specs check.
type kubeconfigFile struct {
	CurrentContext string `json:"current-context"`
	Clusters       []struct {
		Name    string `json:"name"`
		Cluster struct {
			Server                   string `json:"server"`
			CertificateAuthorityData string `json:"certificate-authority-data"`
		} `json:"cluster"`
	} `json:"clusters"`
}

// fakeKubeAPI is a TLS Kubernetes API server that accepts the device
// plugin DaemonSet POST, reports it ready (1 of 1 pods) on every GET and
// records the Authorization header of each POST.
type fakeKubeAPI struct {
	srv *httptest.Server

	mu        sync.Mutex
	postAuths []string
}

// newFakeKubeAPI starts a fakeKubeAPI that the spec closes when it ends.
func newFakeKubeAPI() *fakeKubeAPI {
	a := &fakeKubeAPI{}
	a.srv = httptest.NewTLSServer(http.HandlerFunc(a.serve))
	DeferCleanup(a.srv.Close)
	return a
}

func (a *fakeKubeAPI) serve(w http.ResponseWriter, r *http.Request) {
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == daemonSetsPath:
		a.mu.Lock()
		defer a.mu.Unlock()
		a.postAuths = append(a.postAuths, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusCreated)
	case r.Method == http.MethodGet && r.URL.Path == daemonSetPath:
		//nolint:errcheck // the client reads what it gets
		_, _ = io.WriteString(w, `{"kind":"DaemonSet","status":{"desiredNumberScheduled":1,"numberReady":1}}`)
	default:
		http.NotFound(w, r)
	}
}

// posts returns the Authorization header of each DaemonSet POST.
func (a *fakeKubeAPI) posts() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.postAuths...)
}

// seed makes a the API endpoint of the next cluster f creates, with a's own
// certificate as the cluster CA (base64 PEM, as DescribeCluster reports it).
func (a *fakeKubeAPI) seed(f *awsfake.Fake) {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.srv.Certificate().Raw})
	f.Store.SeedNextClusterEndpoint(a.srv.URL, base64.StdEncoding.EncodeToString(ca))
}

// EKS Mock E2E drives the eks provider's Create, WriteKubeconfig and Delete
// end to end against the stateful in-memory fake of every AWS service it
// calls, with the real pkg/cleanup teardown underneath. Every spec is
// credential-free and carries Label("mock", "eks"), so the CI mock job
// (--label-filter='mock') selects it.
var _ = Describe("EKS Mock E2E", Label("mock", "eks"), func() {
	// Mutations: skip the Classic ELB deletion in pkg/cleanup -> Delete's
	// leak check names the classic load balancer -> RED; skip the ELBv2 one
	// -> RED the same way; write the kubeconfig with any endpoint but
	// DescribeCluster's -> the server check RED.
	It("creates a CPU cluster, writes its kubeconfig and deletes it", func() {
		f := awsfake.New()
		f.Store.StrictDependencies()
		p, cacheFile := newProvider(testutil.ValidEKSEnvironment(), f)

		Expect(p.Create()).To(Succeed())
		st := recordedStatus(cacheFile)
		Expect(st.ClusterName).To(Equal("test-eks"))

		kubeconfigPath := filepath.Join(GinkgoT().TempDir(), "kubeconfig")
		Expect(p.WriteKubeconfig(kubeconfigPath)).To(Succeed())
		data, err := os.ReadFile(kubeconfigPath) // #nosec G304 -- kubeconfigPath is in GinkgoT().TempDir()
		Expect(err).NotTo(HaveOccurred())
		var kc kubeconfigFile
		Expect(yaml.Unmarshal(data, &kc)).To(Succeed())
		Expect(kc.CurrentContext).To(Equal("test-eks"))
		Expect(kc.Clusters).To(HaveLen(1))
		// The fake's default endpoint and CA for a cluster named test-eks.
		Expect(kc.Clusters[0].Cluster.Server).To(Equal("https://test-eks.fake-eks.local"))
		Expect(kc.Clusters[0].Cluster.CertificateAuthorityData).To(Equal(base64.StdEncoding.EncodeToString([]byte("fake-ca"))))

		seedServiceLoadBalancers(f, st)
		counts := f.Store.ResourceCounts()
		Expect(counts["loadbalancers"]).To(Equal(1))
		Expect(counts["classicloadbalancers"]).To(Equal(1))
		Expect(counts["clusters"]).To(Equal(1))
		Expect(counts["nodegroups"]).To(Equal(1))

		Expect(p.Delete()).To(Succeed())
		Expect(verifyTeardown(f, st)).To(Succeed())
		Expect(f.Store.Empty()).To(BeTrue(), "left after delete: %v", f.Store.ResourceCounts())
	})

	// Mutations: install the device plugin only when
	// spec.eks.devicePlugin.install is explicitly true -> no POST -> RED;
	// give an x86_64 NVIDIA type the standard AMI -> no NVIDIA AMI, so no
	// POST -> RED; send the POST without the token -> the Authorization
	// check RED.
	It("installs the device plugin for an NVIDIA node group", func() {
		api := newFakeKubeAPI()
		f := awsfake.New()
		f.Store.StrictDependencies()
		api.seed(f)
		env := testutil.ValidEKSEnvironment()
		env.Spec.EKS.NodeGroups = []v1alpha1.EKSNodeGroupSpec{{Name: "gpu", InstanceType: "g4dn.xlarge", Count: 1}}
		p, _ := newProvider(env, f)

		Expect(p.Create()).To(Succeed())
		Expect(api.posts()).To(Equal([]string{"Bearer k8s-aws-v1.fake"}))
		created := f.Store.Inputs("CreateNodegroup")
		Expect(created).To(HaveLen(1))
		in, ok := created[0].(*awseks.CreateNodegroupInput)
		Expect(ok).To(BeTrue(), "CreateNodegroup input has type %T", created[0])
		Expect(aws.ToString(in.NodegroupName)).To(Equal("gpu"))
		Expect(in.AmiType).To(Equal(ekstypes.AMITypes("AL2023_x86_64_NVIDIA")))

		Expect(p.Delete()).To(Succeed())
		Expect(f.Store.Empty()).To(BeTrue(), "left after delete: %v", f.Store.ResourceCounts())
	})

	// Each entry fails one create call; the error is the pkg/provider/eks
	// TestCreateRollsBackAtEveryStep row for that call, and the rollback
	// leaves nothing. The CreateNodegroup entry lets the first of the two
	// node groups be created, so the rollback has one to delete.
	// Mutations: skip node-group deletion in the rollback (pkg/cleanup) ->
	// the CreateNodegroup entry RED; skip the IAM role deletion -> the
	// CreateCluster and CreateNodegroup entries RED.
	DescribeTable("rolls back to an empty account",
		func(method string, passes int, want func(f *awsfake.Fake) string) {
			f := awsfake.New()
			f.Store.StrictDependencies()
			for range passes {
				f.Store.FailNext(method, nil)
			}
			f.Store.FailNext(method, errors.New("injected"))
			p, _ := newProvider(twoGroupEnv(), f)

			err := p.Create()
			Expect(err).To(MatchError(createErrPrefix + want(f)))
			Expect(f.Store.Empty()).To(BeTrue(), "left after the rollback: %v", f.Store.ResourceCounts())
		},
		Entry("CreateVpc", "CreateVpc", 0, func(*awsfake.Fake) string {
			return "create network: create vpc: injected"
		}),
		Entry("CreateRole", "CreateRole", 0, func(*awsfake.Fake) string {
			return "create iam roles: create role test-eks-eks-cluster: injected"
		}),
		Entry("CreateCluster", "CreateCluster", 0, func(*awsfake.Fake) string {
			return "create cluster: injected"
		}),
		// The node groups are created in parallel, so which one fails is up
		// to the scheduler; its name comes from the failed call's input.
		Entry("CreateNodegroup", "CreateNodegroup", 1, func(f *awsfake.Fake) string {
			GinkgoHelper()
			created := f.Store.Inputs("CreateNodegroup")
			Expect(created).To(HaveLen(2))
			in, ok := created[1].(*awseks.CreateNodegroupInput)
			Expect(ok).To(BeTrue(), "CreateNodegroup input has type %T", created[1])
			name := aws.ToString(in.NodegroupName)
			Expect(name).To(BeElementOf("cpu", "gpu"))
			return "create node groups: create node group " + name + ": injected"
		}),
	)

	// Mutation: treat an IAM NoSuchEntity as a failure in the role teardown
	// (pkg/cleanup) -> the second Delete RED.
	It("deletes idempotently", func() {
		f := awsfake.New()
		f.Store.StrictDependencies()
		p, _ := newProvider(testutil.ValidEKSEnvironment(), f)

		Expect(p.Create()).To(Succeed())
		Expect(f.Store.Empty()).To(BeFalse())
		Expect(p.Delete()).To(Succeed())
		Expect(f.Store.Empty()).To(BeTrue(), "left after the first delete: %v", f.Store.ResourceCounts())
		Expect(p.Delete()).To(Succeed())
		Expect(f.Store.Empty()).To(BeTrue(), "left after the second delete: %v", f.Store.ResourceCounts())
	})
})
