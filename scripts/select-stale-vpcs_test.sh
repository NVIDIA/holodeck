#!/usr/bin/env bash
# Copyright 2026 NVIDIA CORPORATION
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Tests for select-stale-vpcs.sh. PATH-shim `aws` and `gh` stubs serve canned
# describe-vpcs, describe-instances, eks list-clusters, eks describe-cluster
# and workflow run text, and log every call; no AWS or GitHub call is ever
# made.
#
# Needs GNU date (as on the Linux CI runners). On macOS, put a `date` shim
# that execs gdate first on PATH.

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SUBJECT="$SCRIPT_DIR/select-stale-vpcs.sh"

if [[ "$(date -u -d @0 +%s 2>/dev/null)" != "0" ]]; then
	echo "FATAL: GNU date (date -d) is required; on macOS shim date to gdate" >&2
	exit 1
fi

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# 2026-11-26T12:00:00Z
NOW=1795694400

mkdir -p "$WORK/bin"
cat >"$WORK/bin/aws" <<'STUB'
#!/usr/bin/env bash
# Fake aws. Appends each call's arguments to $FIXTURES/calls and serves
# $FIXTURES/vpcs, $FIXTURES/instances-<vpc>, $FIXTURES/clusters and
# $FIXTURES/describe-<cluster>; a sibling <file>.rc makes that call fail with
# the rc it holds, printing <file>.stderr when it exists. Any call whose shape
# differs from the production call is rejected with rc 97.
set -euo pipefail
args="$*"
printf '%s\n' "$args" >>"$FIXTURES/calls"
case "$args" in
"ec2 describe-vpcs --region us-west-2 --filters Name=tag:Project,Values=holodeck Name=tag:Environment,Values=cicd Name=tag:GitHubRepository,Values=?* Name=tag:GitHubRunId,Values=?* --query Vpcs[].[VpcId,Tags[?Key=='GitHubRepository']|[0].Value,Tags[?Key=='GitHubRunId']|[0].Value] --output text")
	f="$FIXTURES/vpcs"
	;;
"ec2 describe-instances --region us-west-2 --filters Name=vpc-id,Values="*" Name=instance-state-name,Values=pending,running,stopping,stopped,shutting-down --query Reservations[].Instances[].[InstanceId,LaunchTime] --output text")
	vpc=${args#*Name=vpc-id,Values=}
	vpc=${vpc%% *}
	f="$FIXTURES/instances-$vpc"
	;;
"eks list-clusters --region us-west-2 --query clusters --output text")
	f="$FIXTURES/clusters"
	;;
"eks describe-cluster --region us-west-2 --name "*" --query [cluster.resourcesVpcConfig.vpcId,cluster.createdAt] --output text")
	name=${args#*--name }
	name=${name%% *}
	f="$FIXTURES/describe-$name"
	;;
*)
	echo "aws stub: unexpected call: $args" >&2
	exit 97
	;;
esac
if [[ -f "$f.rc" ]]; then
	if [[ -f "$f.stderr" ]]; then
		cat "$f.stderr" >&2
	else
		echo "aws stub: simulated failure" >&2
	fi
	exit "$(cat "$f.rc")"
fi
if [[ ! -f "$f" ]]; then
	echo "aws stub: no fixture $f" >&2
	exit 98
fi
cat "$f"
STUB
cat >"$WORK/bin/gh" <<'STUB'
#!/usr/bin/env bash
# Fake gh. Appends "gh " and each call's arguments to $FIXTURES/calls and
# serves $FIXTURES/run-<id>, the status of that workflow run. A sibling
# <file>.stderr makes the call fail as gh does for an HTTP error: the answer's
# JSON on stdout, that text on stderr, rc 1. Any other call is rejected with
# rc 97.
set -euo pipefail
args="$*"
printf 'gh %s\n' "$args" >>"$FIXTURES/calls"
if [[ ! $args =~ ^api\ repos/[^/\ ]+/[^/\ ]+/actions/runs/([^/\ ]+)\ --jq\ \.status$ ]]; then
	echo "gh stub: unexpected call: $args" >&2
	exit 97
fi
f="$FIXTURES/run-${BASH_REMATCH[1]}"
if [[ -f "$f.stderr" ]]; then
	printf '{"message":"simulated failure"}'
	cat "$f.stderr" >&2
	exit 1
fi
if [[ ! -f "$f" ]]; then
	echo "gh stub: no fixture $f" >&2
	exit 98
fi
cat "$f"
STUB
chmod +x "$WORK/bin/aws" "$WORK/bin/gh"

for tool in aws gh; do
	if [[ "$(PATH="$WORK/bin:$PATH" command -v "$tool")" != "$WORK/bin/$tool" ]]; then
		echo "FATAL: $tool stub is not first on PATH" >&2
		exit 1
	fi
done

pass=0
fail=0
rc=0
FIX=""

# new_fixtures: a new fixture directory whose eks list-clusters lists no
# cluster, and whose workflow run 101 is completed.
new_fixtures() {
	FIX=$(mktemp -d "$WORK/fix.XXXXXX")
	: >"$FIX/clusters"
	run_status 101 completed
}

# vpcs <id>...: describe-vpcs text output (one line per VPC, or empty), each
# VPC tagged with run 101 of o/r.
vpcs() {
	: >"$FIX/vpcs"
	while [[ $# -gt 0 ]]; do
		vpc_of_run "$1" o/r 101
		shift
	done
}

# vpc_of_run <vpc> <repository> <run-id>: adds a VPC with those tags to the
# describe-vpcs text output.
vpc_of_run() {
	printf '%s\t%s\t%s\n' "$1" "$2" "$3" >>"$FIX/vpcs"
}

# run_status <run-id> <status>: the GitHub API's status of that workflow run.
run_status() {
	printf '%s\n' "$2" >"$FIX/run-$1"
}

# run_fails <run-id> <stderr>: gh cannot read that run and prints <stderr>.
run_fails() {
	printf '%s\n' "$2" >"$FIX/run-$1.stderr"
}

# instances <vpc> [<instance-id> <launch-time>]...: describe-instances text output.
instances() {
	local vpc=$1
	shift
	: >"$FIX/instances-$vpc"
	while [[ $# -gt 0 ]]; do
		printf '%s\t%s\n' "$1" "$2" >>"$FIX/instances-$vpc"
		shift 2
	done
}

# clusters <name>...: eks list-clusters text output, which the aws CLI prints
# as one tab-separated line, like describe-vpcs (or empty).
clusters() {
	if [[ $# -eq 0 ]]; then
		: >"$FIX/clusters"
	else
		(
			IFS=$'\t'
			printf '%s\n' "$*"
		) >"$FIX/clusters"
	fi
}

# cluster <name> <vpc> <created-at>: eks describe-cluster text output.
cluster() {
	printf '%s\t%s\n' "$2" "$3" >"$FIX/describe-$1"
}

# fail_call <fixture> <rc> [<stderr>]: that aws call exits <rc>, printing
# <stderr> when given.
fail_call() {
	echo "$2" >"$FIX/$1.rc"
	if [[ $# -gt 2 ]]; then
		printf '%s\n' "$3" >"$FIX/$1.stderr"
	fi
}

# run <command>...: runs with the stub first on PATH and no usable AWS credentials.
run() {
	rc=0
	env -u AWS_ACCESS_KEY_ID -u AWS_SECRET_ACCESS_KEY -u AWS_SESSION_TOKEN -u AWS_PROFILE \
		AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null \
		FIXTURES="$FIX" PATH="$WORK/bin:$PATH" \
		"$@" >"$WORK/out" 2>"$WORK/err" || rc=$?
}

# run_default: the production invocation, min age 6h, region us-west-2, fixed now.
run_default() {
	run env AWS_REGION=us-west-2 HOLODECK_NOW_EPOCH="$NOW" bash "$SUBJECT" 6
}

# check <name> <want-rc> <want-stdout> [<want-stderr-line> [<want-call>]]
#   want-stdout "" means stdout must be zero bytes; otherwise stdout must be
#   exactly that text plus one newline.
#   want-stderr-line "" means stderr must be empty; otherwise that exact line
#   must appear on stderr.
#   want-call, when given, is an aws call (its arguments) that must appear as
#   an exact line in $FIX/calls.
check() {
	check_stderr_as line "$@"
}

# check_only_stderr <name> <want-rc> <want-stdout> <want-stderr> [<want-call>]
#   as check, but stderr must be exactly <want-stderr> plus one newline: a
#   second line, such as a repeated warning or the aws CLI's own error, fails.
check_only_stderr() {
	check_stderr_as exact "$@"
}

# check_stderr_as <line|exact> <check arguments>...: check's body; line
# finds want-stderr-line among the stderr lines, exact compares all of stderr.
check_stderr_as() {
	local mode=$1 name=$2 want_rc=$3 want_out=$4 want_err=${5:-} want_call=${6:-} ok=1
	if [[ $rc -ne $want_rc ]]; then
		ok=0
	fi
	if [[ -z $want_out ]]; then
		if [[ -s "$WORK/out" ]]; then ok=0; fi
	else
		if ! cmp -s "$WORK/out" <(printf '%s\n' "$want_out"); then ok=0; fi
	fi
	if [[ -z $want_err ]]; then
		if [[ -s "$WORK/err" ]]; then ok=0; fi
	elif [[ $mode == exact ]]; then
		if ! cmp -s "$WORK/err" <(printf '%s\n' "$want_err"); then ok=0; fi
	else
		if ! grep -qxF -- "$want_err" "$WORK/err"; then ok=0; fi
	fi
	if [[ -n $want_call ]] && ! grep -qxF -- "$want_call" "$FIX/calls" 2>/dev/null; then
		ok=0
	fi
	if [[ $ok -eq 1 ]]; then
		echo "PASS $name (rc=$rc)"
		pass=$((pass + 1))
	else
		echo "FAIL $name: rc=$rc want $want_rc; stdout='$(cat "$WORK/out")' want '$want_out'"
		sed 's/^/    stderr: /' "$WORK/err"
		if [[ -n $want_call ]]; then
			echo "    want call: $want_call"
			sed 's/^/    call: /' "$FIX/calls" 2>/dev/null || true
		fi
		fail=$((fail + 1))
	fi
}

T_1H=2026-11-26T11:00:00+00:00
T_6H=2026-11-26T06:00:00+00:00
T_7H=2026-11-26T05:00:00+00:00

# A VPC whose only instance launched 1h ago is in use: not selected.
new_fixtures
vpcs vpc-0a1
instances vpc-0a1 i-0a1 "$T_1H"
run_default
check young_1h_skipped 0 "" "skip vpc-0a1: instance i-0a1 launched $T_1H, younger than 6h"

# A VPC whose only instance launched 7h ago is selected.
new_fixtures
vpcs vpc-0b2
instances vpc-0b2 i-0b2 "$T_7H"
run_default
check old_7h_selected 0 "vpc-0b2" ""

# A VPC with no live instance whose workflow run is completed is a leak:
# selected.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
run_default
check no_instances_selected 0 "vpc-0c3" "" "gh api repos/o/r/actions/runs/101 --jq .status"

# While the workflow run is in progress, a VPC with no live instance may be
# one whose instance is not launched yet: not selected.
new_fixtures
vpc_of_run vpc-0c3 o/r 102
instances vpc-0c3
run_status 102 in_progress
run_default
check_only_stderr no_instances_run_in_progress_skipped 0 "" "skip vpc-0c3: no instance, and GitHub run 102 of o/r is in_progress"

# Every status but completed keeps the VPC, as a rerun that waits for a runner.
new_fixtures
vpc_of_run vpc-0c3 o/r 102
instances vpc-0c3
run_status 102 queued
run_default
check_only_stderr no_instances_run_queued_skipped 0 "" "skip vpc-0c3: no instance, and GitHub run 102 of o/r is queued"

# Each VPC goes by its own run, of its own repository.
new_fixtures
vpc_of_run vpc-0c3 o/r 102
vpc_of_run vpc-0d4 o/other.repo 103
instances vpc-0c3
instances vpc-0d4
run_status 102 in_progress
run_status 103 completed
run_default
check own_run_decides 0 "vpc-0d4" "skip vpc-0c3: no instance, and GitHub run 102 of o/r is in_progress" "gh api repos/o/other.repo/actions/runs/103 --jq .status"

# The run is read only for a VPC with no live instance: the age of its
# instance decides for this one, as before.
new_fixtures
vpc_of_run vpc-0b2 o/r 102
instances vpc-0b2 i-0b2 "$T_7H"
run_status 102 in_progress
run_default
check old_7h_run_in_progress_selected 0 "vpc-0b2" ""

# GitHub does not know the run: it was deleted, or the token cannot see the
# repository. The VPC would never be removed if this kept it: selected.
new_fixtures
vpc_of_run vpc-0c3 o/r 102
instances vpc-0c3
run_fails 102 "gh: Not Found (HTTP 404)"
run_default
check_only_stderr no_instances_run_not_found_selected 0 "vpc-0c3" "select-stale-vpcs: GitHub run 102 of o/r not found; selecting vpc-0c3, which has no instance"

# Any other failure to read the run keeps that VPC with a warning, and the
# others are still selected.
new_fixtures
vpc_of_run vpc-0c3 o/r 102
vpc_of_run vpc-0d4 o/r 101
instances vpc-0c3
instances vpc-0d4
run_fails 102 "gh: Server Error (HTTP 502)"
run_default
check_only_stderr no_instances_run_unreadable_skipped 0 "vpc-0d4" "::warning::skip vpc-0c3: no instance, and cannot read GitHub run 102 of o/r: gh: Server Error (HTTP 502)"

# Tags that name no run: kept with a warning, and no GitHub call is made (it
# would add gh's error to stderr).
for tags in "o/r/x 102" "../r 102" "o/.. 102" "o 102" "o/r?x 102" "o/r 0102" "o/r 1/2" "o/r x"; do
	read -r repo id <<<"$tags"
	new_fixtures
	vpc_of_run vpc-0c3 "$repo" "$id"
	instances vpc-0c3
	run_default
	check_only_stderr "no_instances_bad_tags_skipped ($tags)" 0 "" "::warning::skip vpc-0c3: no instance, and its tags name no GitHub run: '$repo' '$id'"
done

# Mixed: only the empty and the 7h VPCs, in input order (not sorted).
new_fixtures
vpcs vpc-0c3 vpc-0a1 vpc-0b2
instances vpc-0c3
instances vpc-0a1 i-0a1 "$T_1H"
instances vpc-0b2 i-0b2 "$T_7H"
run_default
check mixed_input_order 0 "vpc-0c3 vpc-0b2" "skip vpc-0a1: instance i-0a1 launched $T_1H, younger than 6h"

# describe-vpcs fails: exit 3, nothing on stdout.
new_fixtures
fail_call vpcs 254
run_default
check describe_vpcs_fails 3 "" "select-stale-vpcs: aws ec2 describe-vpcs failed in us-west-2"

# describe-instances fails for the second VPC: exit 3, and the first
# (selectable) VPC is not printed either.
new_fixtures
vpcs vpc-0b2 vpc-0d4
instances vpc-0b2 i-0b2 "$T_7H"
instances vpc-0d4
fail_call instances-vpc-0d4 255
run_default
check describe_instances_fails 3 "" "select-stale-vpcs: aws ec2 describe-instances failed for vpc-0d4 in us-west-2"

# An unparseable LaunchTime (aws text output prints None for null): exit 4,
# nothing on stdout, even though an earlier VPC was selectable.
new_fixtures
vpcs vpc-0b2 vpc-0e5
instances vpc-0b2 i-0b2 "$T_7H"
instances vpc-0e5 i-0e5 None
run_default
check unparseable_launch_time 4 "" "select-stale-vpcs: cannot parse LaunchTime 'None' of instance i-0e5 in vpc-0e5"

# No VPCs at all: exit 0, nothing on stdout. eks list-clusters is not
# called (it would fail here): without VPCs there is nothing to check.
new_fixtures
vpcs
fail_call clusters 254
run_default
check no_vpcs 0 "" ""

# Any young instance skips the VPC, not only the first one listed.
new_fixtures
vpcs vpc-0f6
instances vpc-0f6 i-0f6a "$T_7H" i-0f6b "$T_1H"
run_default
check second_instance_young_skipped 0 "" "skip vpc-0f6: instance i-0f6b launched $T_1H, younger than 6h"

# Exactly the floor is not younger than the floor: selected.
new_fixtures
vpcs vpc-0a7
instances vpc-0a7 i-0a7 "$T_6H"
run_default
check exactly_6h_selected 0 "vpc-0a7" ""

# The aws CLI v1 style with milliseconds and Z parses.
new_fixtures
vpcs vpc-0a8
instances vpc-0a8 i-0a8 2026-11-26T05:00:00.000Z
run_default
check millis_z_selected 0 "vpc-0a8" ""

# A timestamp of the right shape that date rejects: exit 4.
new_fixtures
vpcs vpc-0a9
instances vpc-0a9 i-0a9 2026-13-45T25:61:00+00:00
run_default
check invalid_calendar_time 4 "" "select-stale-vpcs: cannot parse LaunchTime '2026-13-45T25:61:00+00:00' of instance i-0a9 in vpc-0a9"

# An empty LaunchTime: GNU date reads "" as today 00:00, which would look
# 12h old. It must be rejected, not treated as old.
new_fixtures
vpcs vpc-0b1
instances vpc-0b1 i-0b1 ""
run_default
check empty_launch_time 4 "" "select-stale-vpcs: cannot parse LaunchTime '' of instance i-0b1 in vpc-0b1"

# Usage errors: exit 2, nothing on stdout, no aws call needed.
new_fixtures
vpcs vpc-0b2
instances vpc-0b2 i-0b2 "$T_7H"
run env AWS_REGION=us-west-2 HOLODECK_NOW_EPOCH="$NOW" bash "$SUBJECT" six
check usage_bad_min_age 2 "" "select-stale-vpcs: usage: select-stale-vpcs.sh <min-age-hours>"

run env -u AWS_REGION HOLODECK_NOW_EPOCH="$NOW" bash "$SUBJECT" 6
check usage_no_region 2 "" "select-stale-vpcs: AWS_REGION is not set"

run env AWS_REGION=us-west-2 HOLODECK_NOW_EPOCH=yesterday bash "$SUBJECT" 6
check usage_bad_now 2 "" "select-stale-vpcs: HOLODECK_NOW_EPOCH is not an epoch: 'yesterday'"

# The eks cases: vpc-0c3 has no live instance, so only an eks cluster in it
# can keep it from being selected. DC is the describe-cluster call for ci1-a.
DC="eks describe-cluster --region us-west-2 --name ci1-a --query [cluster.resourcesVpcConfig.vpcId,cluster.createdAt] --output text"

# An eks cluster created 1h ago keeps its VPC.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
cluster ci1-a vpc-0c3 "$T_1H"
run_default
check eks_young_cluster_skipped 0 "" "skip vpc-0c3: eks cluster ci1-a created $T_1H, younger than 6h"

# An eks cluster created 7h ago does not.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
cluster ci1-a vpc-0c3 "$T_7H"
run_default
check eks_old_cluster_selected 0 "vpc-0c3" "" "$DC"

# A cluster exactly the floor old is not younger than the floor.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
cluster ci1-a vpc-0c3 "$T_6H"
run_default
check eks_exactly_6h_selected 0 "vpc-0c3" "" "$DC"

# A young cluster in a VPC that describe-vpcs did not return keeps nothing.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
cluster ci1-a vpc-0zz "$T_1H"
run_default
check eks_other_vpc_ignored 0 "vpc-0c3" "" "$DC"

# The aws CLI v1 prints createdAt as the wire value, a decimal epoch (T-8h).
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
cluster ci1-a vpc-0c3 1795665600.123
run_default
check eks_epoch_created_at 0 "vpc-0c3" "" "$DC"

# eks list-clusters fails: exit 3, nothing on stdout.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
fail_call clusters 254
run_default
check eks_list_clusters_fails 3 "" "select-stale-vpcs: aws eks list-clusters failed in us-west-2"

# eks list-clusters is denied, as for a principal with only the EC2
# permissions the selector needed before EKS support: the one warning is all
# of stderr (not the CLI's error, not twice), and the VPCs are selected by
# their instances alone, as before.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
fail_call clusters 254 \
	"An error occurred (AccessDeniedException) when calling the ListClusters operation: User: arn:aws:iam::123456789012:user/ci is not authorized to perform: eks:ListClusters on resource: arn:aws:eks:us-west-2:123456789012:cluster/*"
run_default
check_only_stderr eks_list_clusters_denied_selected 0 "vpc-0c3" "select-stale-vpcs: eks:ListClusters is denied in us-west-2; selecting without the EKS cluster-age check"

# eks list-clusters fails with another AWS error code whose message says
# AccessDenied: only the CLI's (AccessDeniedException) code is a denial, so
# this exits 3, as before.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
fail_call clusters 254 \
	"An error occurred (ThrottlingException) when calling the ListClusters operation: AccessDenied lookalike"
run_default
check eks_list_clusters_lookalike_fails 3 "" "select-stale-vpcs: aws eks list-clusters failed in us-west-2"

# eks list-clusters fails with another AWS error code: exit 3, as before.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
fail_call clusters 254 \
	"An error occurred (ExpiredTokenException) when calling the ListClusters operation: The security token included in the request is expired"
run_default
check eks_list_clusters_other_error_fails 3 "" "select-stale-vpcs: aws eks list-clusters failed in us-west-2"

# eks describe-cluster fails for another reason than a missing cluster:
# exit 3, nothing on stdout.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
fail_call describe-ci1-a 254
run_default
check eks_describe_cluster_fails 3 "" "select-stale-vpcs: aws eks describe-cluster failed for ci1-a in us-west-2"

# A cluster deleted between list-clusters and describe-cluster is skipped.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
fail_call describe-ci1-a 254 \
	"An error occurred (ResourceNotFoundException) when calling the DescribeCluster operation: No cluster found for name: ci1-a."
run_default
check eks_cluster_vanished 0 "vpc-0c3" "skip eks cluster ci1-a: deleted during the sweep"

# An unparseable createdAt (aws text output prints None for null): exit 4.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a
cluster ci1-a vpc-0c3 None
run_default
check eks_unparseable_created_at 4 "" "select-stale-vpcs: cannot parse createdAt 'None' of eks cluster ci1-a"

# Two clusters, listed on one line. DC_B is the describe-cluster call for
# ci1-b, the second one listed.
DC_B="eks describe-cluster --region us-west-2 --name ci1-b --query [cluster.resourcesVpcConfig.vpcId,cluster.createdAt] --output text"

# Two clusters created 1h ago, one in each of two VPCs without instances, as
# two creates within 6h before either has nodes: both VPCs are kept, the
# first one too.
new_fixtures
vpcs vpc-0c3 vpc-0d4
instances vpc-0c3
instances vpc-0d4
clusters ci1-a ci1-b
cluster ci1-a vpc-0c3 "$T_1H"
cluster ci1-b vpc-0d4 "$T_1H"
run_default
check eks_two_young_clusters_first_vpc_skipped 0 "" "skip vpc-0c3: eks cluster ci1-a created $T_1H, younger than 6h"
check eks_two_young_clusters_second_vpc_skipped 0 "" "skip vpc-0d4: eks cluster ci1-b created $T_1H, younger than 6h"

# A young cluster listed after an old one in the same VPC keeps the VPC.
new_fixtures
vpcs vpc-0c3
instances vpc-0c3
clusters ci1-a ci1-b
cluster ci1-a vpc-0c3 "$T_7H"
cluster ci1-b vpc-0c3 "$T_1H"
run_default
check eks_young_after_old_same_vpc_skipped 0 "" "skip vpc-0c3: eks cluster ci1-b created $T_1H, younger than 6h" "$DC_B"

# A young cluster listed after an old one in another VPC keeps its own VPC;
# the old one's VPC is selected.
new_fixtures
vpcs vpc-0c3 vpc-0d4
instances vpc-0c3
instances vpc-0d4
clusters ci1-a ci1-b
cluster ci1-a vpc-0c3 "$T_7H"
cluster ci1-b vpc-0d4 "$T_1H"
run_default
check eks_young_after_old_other_vpc_skipped 0 "vpc-0c3" "skip vpc-0d4: eks cluster ci1-b created $T_1H, younger than 6h" "$DC_B"

echo "passed=$pass failed=$fail"
if [[ $fail -ne 0 ]]; then
	exit 1
fi
