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

# Usage: select-stale-vpcs.sh <min-age-hours>
#
# Prints, space-separated on stdout, the IDs of the VPCs in $AWS_REGION
# tagged Project=holodeck, Environment=cicd, a non-empty GitHubRepository and
# a non-empty GitHubRunId that hold no EKS cluster created and no
# non-terminated instance launched less than <min-age-hours> ago. A VPC
# without the two GitHub tags was not created by a GitHub Actions run and is
# never selected. Skipped VPCs are logged on stderr. The EKS clusters are
# listed only when there is a VPC to check; a cluster deleted between
# list-clusters and describe-cluster is skipped.
#
# A VPC with no non-terminated instance is a leak, or belongs to a run that has
# not launched its instance yet. AWS does not say when a VPC was created, so
# gh reads the status of the workflow run that the tags name:
#   completed               the VPC is selected
#   any other status        it is skipped
#   not found               it is selected, with a line on stderr: the run was
#                           deleted, or the token cannot see its repository
#   not read, or bad tags   it is skipped, with a ::warning:: line on stderr
# gh takes its token from GH_TOKEN.
#
# When list-clusters fails with AccessDeniedException, one warning is
# printed on stderr and the VPCs are selected by their instances alone.
#
# Fails closed: on any other error nothing is printed on stdout.
#
# Exit codes:
#   0  success (stdout is empty when nothing is selected)
#   2  usage error: bad <min-age-hours>, AWS_REGION unset, bad HOLODECK_NOW_EPOCH
#   3  an aws call failed
#   4  a LaunchTime or an EKS cluster createdAt could not be parsed
#
# HOLODECK_NOW_EPOCH overrides the current time (seconds since the epoch).
# Timestamps are parsed with GNU date -d, as on the Linux CI runners.

set -euo pipefail

LIVE_STATES="pending,running,stopping,stopped,shutting-down"
# ISO 8601 as printed by the aws CLI: 2026-11-26T05:00:00+00:00 or 2026-11-26T05:00:00.000Z
TS_RE='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-][0-9]{2}:[0-9]{2})$'

die() {
	local rc=$1
	shift
	echo "select-stale-vpcs: $*" >&2
	exit "$rc"
}

# to_epoch <timestamp>: prints seconds since the epoch, or returns 1.
to_epoch() {
	local ts=$1 epoch
	[[ $ts =~ $TS_RE ]] || return 1
	epoch=$(date -u -d "$ts" +%s 2>/dev/null) || return 1
	[[ $epoch =~ ^[0-9]+$ ]] || return 1
	printf '%s\n' "$epoch"
}

# created_epoch <createdAt>: prints seconds since the epoch of an EKS
# cluster's createdAt, which the aws CLI v2 prints in the ISO form and v1 as
# the wire value, a decimal epoch; or returns 1.
created_epoch() {
	local ts=$1
	if [[ $ts =~ ^([1-9][0-9]*)(\.[0-9]+)?$ ]]; then
		printf '%s\n' "${BASH_REMATCH[1]}"
		return 0
	fi
	to_epoch "$ts"
}

# run_over <vpc> <repository> <run-id>: returns 0 when the workflow run that
# made <vpc> no longer uses it, as far as GitHub says; or says why not on
# stderr and returns 1.
run_over() {
	local vpc=$1 repo=$2 run_id=$3 status
	if [[ ! $repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ || /$repo/ == */./* || /$repo/ == */../* ||
		! $run_id =~ ^[1-9][0-9]*$ ]]; then
		echo "::warning::skip $vpc: no instance, and its tags name no GitHub run: '$repo' '$run_id'" >&2
		return 1
	fi
	if ! status=$(gh api "repos/$repo/actions/runs/$run_id" --jq .status 2>"$errfile"); then
		if grep -qF '(HTTP 404)' "$errfile"; then
			echo "select-stale-vpcs: GitHub run $run_id of $repo not found; selecting $vpc, which has no instance" >&2
			return 0
		fi
		echo "::warning::skip $vpc: no instance, and cannot read GitHub run $run_id of $repo: $(head -n 1 "$errfile")" >&2
		return 1
	fi
	if [[ $status != completed ]]; then
		echo "skip $vpc: no instance, and GitHub run $run_id of $repo is $status" >&2
		return 1
	fi
}

if [[ $# -ne 1 || ! $1 =~ ^[1-9][0-9]*$ ]]; then
	die 2 "usage: select-stale-vpcs.sh <min-age-hours>"
fi
min_age_hours=$1
min_age_secs=$((min_age_hours * 3600))

if [[ -z ${AWS_REGION:-} ]]; then
	die 2 "AWS_REGION is not set"
fi

now=${HOLODECK_NOW_EPOCH:-$(date -u +%s)}
if [[ ! $now =~ ^[1-9][0-9]*$ ]]; then
	die 2 "HOLODECK_NOW_EPOCH is not an epoch: '$now'"
fi

# One "<vpc> <GitHubRepository> <GitHubRunId>" line, tab-separated, per VPC.
if ! vpcs=$(aws ec2 describe-vpcs --region "$AWS_REGION" \
	--filters "Name=tag:Project,Values=holodeck" "Name=tag:Environment,Values=cicd" \
	"Name=tag:GitHubRepository,Values=?*" "Name=tag:GitHubRunId,Values=?*" \
	--query "Vpcs[].[VpcId,Tags[?Key=='GitHubRepository']|[0].Value,Tags[?Key=='GitHubRunId']|[0].Value]" \
	--output text); then
	die 3 "aws ec2 describe-vpcs failed in $AWS_REGION"
fi

# young_clusters holds one "<vpc> <name> <createdAt>" line, tab-separated,
# per EKS cluster created less than <min-age-hours> ago.
young_clusters=""
if [[ -n $vpcs ]]; then
	errfile=$(mktemp)
	trap 'rm -f "$errfile"' EXIT
	# A principal without eks:ListClusters cannot see EKS: holodeck is open
	# source and each user runs it with their own AWS identity. Select by
	# instances alone, as before EKS support. That cannot delete a cluster
	# this does not see: deleting the subnets of a VPC that still holds a
	# live EKS cluster fails with DependencyViolation. Any other failure
	# still exits 3.
	if ! clusters=$(aws eks list-clusters --region "$AWS_REGION" --query clusters --output text 2>"$errfile"); then
		if ! grep -qF '(AccessDeniedException)' "$errfile"; then
			cat "$errfile" >&2
			die 3 "aws eks list-clusters failed in $AWS_REGION"
		fi
		echo "select-stale-vpcs: eks:ListClusters is denied in $AWS_REGION; selecting without the EKS cluster-age check" >&2
		clusters=""
	fi
	for name in $clusters; do
		if ! described=$(aws eks describe-cluster --region "$AWS_REGION" --name "$name" \
			--query '[cluster.resourcesVpcConfig.vpcId,cluster.createdAt]' --output text 2>"$errfile"); then
			if grep -q ResourceNotFoundException "$errfile"; then
				echo "skip eks cluster $name: deleted during the sweep" >&2
				continue
			fi
			cat "$errfile" >&2
			die 3 "aws eks describe-cluster failed for $name in $AWS_REGION"
		fi
		IFS=$'\t' read -r cluster_vpc created_at <<<"$described"
		if ! created=$(created_epoch "$created_at"); then
			die 4 "cannot parse createdAt '$created_at' of eks cluster $name"
		fi
		if ((now - created < min_age_secs)); then
			young_clusters+="$cluster_vpc"$'\t'"$name"$'\t'"$created_at"$'\n'
		fi
	done
fi

selected=""
while IFS=$'\t' read -r vpc repo run_id <&3; do
	[[ -n $vpc ]] || continue
	young=""
	while IFS=$'\t' read -r cluster_vpc name created_at; do
		if [[ $cluster_vpc == "$vpc" ]]; then
			young="eks cluster $name created $created_at"
			break
		fi
	done <<<"$young_clusters"

	if ! instances=$(aws ec2 describe-instances --region "$AWS_REGION" \
		--filters "Name=vpc-id,Values=$vpc" "Name=instance-state-name,Values=$LIVE_STATES" \
		--query "Reservations[].Instances[].[InstanceId,LaunchTime]" --output text); then
		die 3 "aws ec2 describe-instances failed for $vpc in $AWS_REGION"
	fi

	while IFS=$'\t' read -r id ts; do
		[[ -n $id ]] || continue
		if ! launched=$(to_epoch "$ts"); then
			die 4 "cannot parse LaunchTime '$ts' of instance $id in $vpc"
		fi
		if ((now - launched < min_age_secs)); then
			young="instance $id launched $ts"
			break
		fi
	done <<<"$instances"

	if [[ -n $young ]]; then
		echo "skip $vpc: $young, younger than ${min_age_hours}h" >&2
	elif [[ -n $instances ]] || run_over "$vpc" "$repo" "$run_id"; then
		selected="${selected:+$selected }$vpc"
	fi
done 3<<<"$vpcs"

if [[ -n $selected ]]; then
	printf '%s\n' "$selected"
fi
