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

package cleanup_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancing"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/internal/aws/awsfake"
	"github.com/NVIDIA/holodeck/pkg/cleanup"
)

// The GitHub Actions run that made the environments of the VPC cleanup
// tests, and the account and token those tests use.
const (
	sweepAccount   = "123456789012"
	foreignAccount = "999999999999"
	sweepRepo      = "NVIDIA/holodeck"
	sweepRunID     = "4242"
	sweepRunNum    = "77"
	taggedWorkflow = ".github/workflows/e2e.yaml"
	sweepSHA       = "0123abcd89abcdef0123456789abcdef01234567"
	sweepToken     = "fake-token"
)

// sweepTags returns the tags holodeck gives each resource of environment
// name when attempt of run sweepRunID makes it.
func sweepTags(name, attempt string) []ec2types.Tag {
	kv := [][2]string{
		{"Product", "Cloud Native"},
		{"Name", name},
		{"Project", "holodeck"},
		{"Environment", "cicd"},
		{"CommitSHA", sweepSHA[:8]},
		{"Actor", "octocat"},
		{"Branch", "main"},
		{"GitHubRepository", sweepRepo},
		{"GitHubRunId", sweepRunID},
		{"GitHubRunNumber", sweepRunNum},
		{"GitHubJob", "e2e"},
		{"GitHubRunAttempt", attempt},
		{"GitHubWorkflow", taggedWorkflow},
	}
	tags := make([]ec2types.Tag, 0, len(kv))
	for _, t := range kv {
		tags = append(tags, ec2types.Tag{Key: aws.String(t[0]), Value: aws.String(t[1])})
	}
	return tags
}

// withTag returns a copy of tags with key set to value, added at the end
// when tags has no such key.
func withTag(tags []ec2types.Tag, key, value string) []ec2types.Tag {
	out := slices.Clone(tags)
	for i, t := range out {
		if aws.ToString(t.Key) == key {
			out[i].Value = aws.String(value)
			return out
		}
	}
	return append(out, ec2types.Tag{Key: aws.String(key), Value: aws.String(value)})
}

// withoutTag returns a copy of tags without key.
func withoutTag(tags []ec2types.Tag, key string) []ec2types.Tag {
	return slices.DeleteFunc(slices.Clone(tags), func(t ec2types.Tag) bool { return aws.ToString(t.Key) == key })
}

// sweepEnv names the resources of one environment seedSweepEnv made.
type sweepEnv struct {
	vpc, subnet, igw, rtb, assoc, mainRtb, defaultSG, sg, instance string
}

// seedSweepEnv makes, through the fake's API, what holodeck leaves of one
// aws environment tagged tags: a VPC, a subnet in testRegion's zone a, an
// attached internet gateway, a route table associated with the subnet, a
// security group with the rules of a single-node environment, and an
// instance. It also adds what AWS makes: with each VPC an untagged main
// route table and an untagged security group named default, and with each
// security group an egress rule that allows all traffic.
func seedSweepEnv(t *testing.T, f *awsfake.Fake, tags []ec2types.Tag) sweepEnv {
	t.Helper()
	ctx := t.Context()
	spec := func(rt ec2types.ResourceType) []ec2types.TagSpecification {
		return []ec2types.TagSpecification{{ResourceType: rt, Tags: slices.Clone(tags)}}
	}
	var e sweepEnv

	vpc, err := f.EC2.CreateVpc(ctx, &ec2.CreateVpcInput{
		CidrBlock: aws.String("10.0.0.0/16"), TagSpecifications: spec(ec2types.ResourceTypeVpc),
	})
	require.NoError(t, err)
	e.vpc = aws.ToString(vpc.Vpc.VpcId)

	sn, err := f.EC2.CreateSubnet(ctx, &ec2.CreateSubnetInput{
		VpcId: aws.String(e.vpc), CidrBlock: aws.String("10.0.0.0/24"),
		AvailabilityZone: aws.String(testRegion + "a"), TagSpecifications: spec(ec2types.ResourceTypeSubnet),
	})
	require.NoError(t, err)
	e.subnet = aws.ToString(sn.Subnet.SubnetId)

	igw, err := f.EC2.CreateInternetGateway(ctx, &ec2.CreateInternetGatewayInput{
		TagSpecifications: spec(ec2types.ResourceTypeInternetGateway),
	})
	require.NoError(t, err)
	e.igw = aws.ToString(igw.InternetGateway.InternetGatewayId)
	_, err = f.EC2.AttachInternetGateway(ctx, &ec2.AttachInternetGatewayInput{
		InternetGatewayId: aws.String(e.igw), VpcId: aws.String(e.vpc),
	})
	require.NoError(t, err)

	rtb, err := f.EC2.CreateRouteTable(ctx, &ec2.CreateRouteTableInput{
		VpcId: aws.String(e.vpc), TagSpecifications: spec(ec2types.ResourceTypeRouteTable),
	})
	require.NoError(t, err)
	e.rtb = aws.ToString(rtb.RouteTable.RouteTableId)
	assoc, err := f.EC2.AssociateRouteTable(ctx, &ec2.AssociateRouteTableInput{
		RouteTableId: aws.String(e.rtb), SubnetId: aws.String(e.subnet),
	})
	require.NoError(t, err)
	e.assoc = aws.ToString(assoc.AssociationId)

	main, err := f.EC2.CreateRouteTable(ctx, &ec2.CreateRouteTableInput{VpcId: aws.String(e.vpc)})
	require.NoError(t, err)
	e.mainRtb = aws.ToString(main.RouteTable.RouteTableId)
	f.Store.RouteTables[e.mainRtb].Associations = []ec2types.RouteTableAssociation{{
		RouteTableAssociationId: aws.String(e.mainRtb + "-main"), RouteTableId: aws.String(e.mainRtb), Main: aws.Bool(true),
	}}

	def, err := f.EC2.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName: aws.String("default"), Description: aws.String("default VPC security group"), VpcId: aws.String(e.vpc),
	})
	require.NoError(t, err)
	e.defaultSG = aws.ToString(def.GroupId)

	sg, err := f.EC2.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName: aws.String(tagValue(tags, "Name") + "-sg"), Description: aws.String("holodeck"),
		VpcId: aws.String(e.vpc), TagSpecifications: spec(ec2types.ResourceTypeSecurityGroup),
	})
	require.NoError(t, err)
	e.sg = aws.ToString(sg.GroupId)
	// The ingress rules of createSecurityGroup in pkg/provider/aws/create.go:
	// SSH and the Kubernetes API from an address range, and all TCP, UDP and
	// ICMP traffic between members of the group.
	fromRange := func(port int32) ec2types.IpPermission {
		return ec2types.IpPermission{
			IpProtocol: aws.String("tcp"), FromPort: aws.Int32(port), ToPort: aws.Int32(port),
			IpRanges: []ec2types.IpRange{{CidrIp: aws.String("10.0.0.0/16")}},
		}
	}
	fromSelf := func(protocol string, from, to int32) ec2types.IpPermission {
		return ec2types.IpPermission{
			IpProtocol: aws.String(protocol), FromPort: aws.Int32(from), ToPort: aws.Int32(to),
			UserIdGroupPairs: []ec2types.UserIdGroupPair{{GroupId: aws.String(e.sg)}},
		}
	}
	_, err = f.EC2.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: aws.String(e.sg),
		IpPermissions: []ec2types.IpPermission{
			fromRange(22), fromRange(443), fromRange(6443),
			fromSelf("tcp", 0, 65535), fromSelf("udp", 0, 65535), fromSelf("icmp", -1, -1),
		},
	})
	require.NoError(t, err)
	f.Store.SecurityGroups[e.sg].IpPermissionsEgress = []ec2types.IpPermission{{
		IpProtocol: aws.String("-1"), IpRanges: []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}},
	}}

	inst, err := f.EC2.RunInstances(ctx, &ec2.RunInstancesInput{
		ImageId: aws.String("ami-fake"), InstanceType: ec2types.InstanceTypeT3Medium,
		MinCount: aws.Int32(1), MaxCount: aws.Int32(1), SubnetId: aws.String(e.subnet),
		SecurityGroupIds: []string{e.sg}, TagSpecifications: spec(ec2types.ResourceTypeInstance),
	})
	require.NoError(t, err)
	e.instance = aws.ToString(inst.Instances[0].InstanceId)
	return e
}

// tagValue returns the value of key in tags, or "".
func tagValue(tags []ec2types.Tag, key string) string {
	for _, t := range tags {
		if aws.ToString(t.Key) == key {
			return aws.ToString(t.Value)
		}
	}
	return ""
}

// requireIntact fails t unless every resource of e is still in the fake's
// store and e's instance still runs.
func requireIntact(t *testing.T, f *awsfake.Fake, e sweepEnv) {
	t.Helper()
	require.Contains(t, f.Store.Vpcs, e.vpc)
	require.Contains(t, f.Store.Subnets, e.subnet)
	require.Contains(t, f.Store.InternetGateways, e.igw)
	require.Len(t, f.Store.InternetGateways[e.igw].Attachments, 1)
	require.Contains(t, f.Store.RouteTables, e.rtb)
	require.Contains(t, f.Store.SecurityGroups, e.sg)
	require.NotEmpty(t, f.Store.SecurityGroups[e.sg].IpPermissions)
	require.NotEmpty(t, f.Store.SecurityGroups[e.sg].IpPermissionsEgress)
	require.Contains(t, f.Store.Instances, e.instance)
	require.Equal(t, ec2types.InstanceStateNameRunning, f.Store.Instances[e.instance].State.Name)
}

// isRead reports whether the fake method only reads.
func isRead(method string) bool {
	for _, p := range []string{"Describe", "List", "Get"} {
		if strings.HasPrefix(method, p) {
			return true
		}
	}
	return false
}

// writesSince returns the calls the fake recorded after the first from
// that are not reads, each as "<method> <target>", in call order.
func writesSince(f *awsfake.Fake, from int) []string {
	log := f.Store.CallLog()
	seen := map[string]int{}
	for _, m := range log[:from] {
		seen[m]++
	}
	out := []string{}
	for _, m := range log[from:] {
		i := seen[m]
		seen[m]++
		if isRead(m) {
			continue
		}
		out = append(out, m+" "+writeTarget(f.Store.Inputs(m)[i]))
	}
	return out
}

// writeTarget returns the resource a write input names.
func writeTarget(in any) string {
	switch v := in.(type) {
	case *ec2.TerminateInstancesInput:
		return strings.Join(v.InstanceIds, ",")
	case *ec2.ModifyNetworkInterfaceAttributeInput:
		return aws.ToString(v.NetworkInterfaceId)
	case *ec2.DeleteNetworkInterfaceInput:
		return aws.ToString(v.NetworkInterfaceId)
	case *ec2.RevokeSecurityGroupIngressInput:
		return aws.ToString(v.GroupId)
	case *ec2.RevokeSecurityGroupEgressInput:
		return aws.ToString(v.GroupId)
	case *ec2.DeleteSecurityGroupInput:
		return aws.ToString(v.GroupId)
	case *ec2.DeleteSubnetInput:
		return aws.ToString(v.SubnetId)
	case *ec2.ReplaceRouteTableAssociationInput:
		return aws.ToString(v.AssociationId) + "->" + aws.ToString(v.RouteTableId)
	case *ec2.DisassociateRouteTableInput:
		return aws.ToString(v.AssociationId)
	case *ec2.DeleteRouteTableInput:
		return aws.ToString(v.RouteTableId)
	case *ec2.DetachInternetGatewayInput:
		return aws.ToString(v.InternetGatewayId) + "@" + aws.ToString(v.VpcId)
	case *ec2.DeleteInternetGatewayInput:
		return aws.ToString(v.InternetGatewayId)
	case *ec2.DeleteVpcInput:
		return aws.ToString(v.VpcId)
	case *ec2.DeleteVolumeInput:
		return aws.ToString(v.VolumeId)
	case *elasticloadbalancingv2.DeleteLoadBalancerInput:
		return aws.ToString(v.LoadBalancerArn)
	case *elasticloadbalancingv2.DeleteListenerInput:
		return aws.ToString(v.ListenerArn)
	case *elasticloadbalancingv2.DeleteTargetGroupInput:
		return aws.ToString(v.TargetGroupArn)
	case *elasticloadbalancing.DeleteLoadBalancerInput:
		return aws.ToString(v.LoadBalancerName)
	case *eks.DeleteClusterInput:
		return aws.ToString(v.Name)
	case *eks.DeleteNodegroupInput:
		return aws.ToString(v.ClusterName) + "/" + aws.ToString(v.NodegroupName)
	case *iam.DetachRolePolicyInput:
		return aws.ToString(v.RoleName)
	case *iam.DeleteRoleInput:
		return aws.ToString(v.RoleName)
	}
	return "?"
}

// fullDelete is the write list of a cleanup that deletes all of e. The
// subnet's route table association goes with the subnet, and the rules of
// e's security group name no other group, so none is revoked.
func fullDelete(e sweepEnv) []string {
	return []string{
		"TerminateInstances " + e.instance,
		"DeleteSecurityGroup " + e.sg,
		"DeleteSubnet " + e.subnet,
		"DeleteRouteTable " + e.rtb,
		"DetachInternetGateway " + e.igw + "@" + e.vpc,
		"DeleteInternetGateway " + e.igw,
		"DeleteVpc " + e.vpc,
	}
}

// ghJob is a job of a run attempt as the GitHub API lists it.
type ghJob struct {
	ID      int64  `json:"id"`
	RunID   int64  `json:"run_id"`
	Attempt int    `json:"run_attempt"`
	Status  string `json:"status"`
}

// ghRun is the workflow run sweepRunID of sweepRepo that a fake GitHub API
// serves: the run, and the jobs of each attempt in pages of PageSize.
type ghRun struct {
	ID       int64
	Number   int64
	Attempt  int
	Status   string
	Path     string
	HeadSHA  string
	Repo     string
	Jobs     map[int][]ghJob
	PageSize int
	// Totals, when it has an entry for an attempt, sets the total_count of
	// each page of that attempt's jobs, from page 1.
	Totals map[int][]int
	// Override serves a request before the defaults do, and reports
	// whether it did.
	Override func(w http.ResponseWriter, r *http.Request) bool
}

// completedJobs returns n completed jobs of attempt of run sweepRunID,
// numbered from first.
func completedJobs(attempt int, first int64, n int) []ghJob {
	jobs := make([]ghJob, 0, n)
	for i := range int64(n) {
		jobs = append(jobs, ghJob{ID: first + i, RunID: 4242, Attempt: attempt, Status: "completed"})
	}
	return jobs
}

// finishedRun returns run sweepRunID finished at its first attempt, with
// three completed jobs served two to a page.
func finishedRun() *ghRun {
	return &ghRun{
		ID: 4242, Number: 77, Attempt: 1, Status: "completed",
		Path: taggedWorkflow, HeadSHA: sweepSHA, Repo: sweepRepo,
		Jobs: map[int][]ghJob{1: completedJobs(1, 101, 3)}, PageSize: 2,
	}
}

// serveGitHub starts a fake GitHub API for run, over HTTPS. It answers 401
// to a request without sweepToken and 404 to any path it does not serve.
func serveGitHub(t *testing.T, run *ghRun) *httptest.Server {
	t.Helper()
	base := "/repos/" + sweepRepo + "/actions/runs/" + sweepRunID
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+sweepToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if run.Override != nil && run.Override(w, r) {
			return
		}
		switch {
		case r.URL.Path == base:
			writeJSON(w, map[string]any{
				"id": run.ID, "run_number": run.Number, "run_attempt": run.Attempt, "status": run.Status,
				"path": run.Path, "head_sha": run.HeadSHA, "repository": map[string]any{"full_name": run.Repo},
			})
		case r.URL.Path == base+"/jobs":
			serveJobs(w, r, run, run.Attempt)
		case strings.HasPrefix(r.URL.Path, base+"/attempts/") && strings.HasSuffix(r.URL.Path, "/jobs"):
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, base+"/attempts/"), "/jobs"))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			serveJobs(w, r, run, n)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// serveJobs serves the page the request names of attempt's jobs.
func serveJobs(w http.ResponseWriter, r *http.Request, run *ghRun, attempt int) {
	jobs, ok := run.Jobs[attempt]
	if !ok {
		http.NotFound(w, r)
		return
	}
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	lo := min((page-1)*run.PageSize, len(jobs))
	hi := min(lo+run.PageSize, len(jobs))
	total := len(jobs)
	if totals, ok := run.Totals[attempt]; ok && page <= len(totals) {
		total = totals[page-1]
	}
	writeJSON(w, map[string]any{"total_count": total, "jobs": jobs[lo:hi]})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// hostTransport sends a request for host, with a path under prefix, to
// srv with prefix cut from the path, and fails any other request without
// sending it. It records the host and path of every request it is given.
type hostTransport struct {
	host, prefix string
	srv          *httptest.Server

	mu   sync.Mutex
	seen []string
}

func (h *hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.seen = append(h.seen, r.URL.Host+r.URL.Path)
	h.mu.Unlock()
	if h.srv == nil || r.URL.Host != h.host || !strings.HasPrefix(r.URL.Path, h.prefix+"/") {
		return nil, fmt.Errorf("request for %s%s refused by the test", r.URL.Host, r.URL.Path)
	}
	out := r.Clone(r.Context())
	out.URL.Host = strings.TrimPrefix(h.srv.URL, "https://")
	out.URL.Path = strings.TrimPrefix(r.URL.Path, h.prefix)
	out.Host = ""
	return h.srv.Client().Transport.RoundTrip(out)
}

// requests returns the host and path of each request h was given, in
// order.
func (h *hostTransport) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.seen)
}

// newSweepCleaner returns a cleaner over f in testRegion that reads the
// caller's account from f's STS and asks gh for the run, with sweepToken.
// GITHUB_TOKEN is unset for the test, so only opts give another token.
func newSweepCleaner(t *testing.T, f *awsfake.Fake, gh *httptest.Server, opts ...cleanup.CleanerOption) *cleanup.Cleaner {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "")
	all := []cleanup.CleanerOption{
		cleanup.WithClock(steppingClock()),
		cleanup.WithSTSClient(f.STS),
		cleanup.WithGitHubToken(sweepToken),
		cleanup.WithGitHubAPI(gh.URL, gh.Client().Transport),
	}
	return newTestCleaner(t, f, append(all, opts...)...)
}

// steppingClock returns a clock that advances a minute at each read, so a
// poll loop bounded by it ends after a few polls.
func steppingClock() func() time.Time {
	var mu sync.Mutex
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Minute)
		return now
	}
}
