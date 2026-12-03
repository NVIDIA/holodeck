#!/usr/bin/env bash
# Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

# Usage: real-eks-gate.sh
#
# Decides whether the paid real-eks job runs for a push. ci.yaml runs on
# pushes to pull-request/<N> branches, whose event payload carries no PR
# labels, so the gate asks gh for the labels of PR <N>.
#
# Reads GITHUB_REF_NAME and GITHUB_REPOSITORY (both set by GitHub Actions)
# and prints exactly one line on stdout, for GITHUB_OUTPUT:
#   run=true   the ref is pull-request/<N> and PR <N> has the label real-eks
#   run=false  anything else
#
# Always exits 0. A ref that is not pull-request/<N> makes no gh call. A
# gh failure prints run=false and a ::warning:: line on stderr.

set -euo pipefail

label=real-eks
ref=${GITHUB_REF_NAME:-}

case "$ref" in
pull-request/*) ;;
*)
	echo "run=false"
	exit 0
	;;
esac

pr=${ref#pull-request/}
if [[ ! $pr =~ ^[0-9]+$ ]]; then
	echo "real-eks gate: not a PR number: $pr" >&2
	echo "run=false"
	exit 0
fi

if ! labels=$(gh pr view "$pr" --repo "${GITHUB_REPOSITORY:-}" --json labels --jq '.labels[].name'); then
	echo "::warning::real-eks gate: gh pr view failed for PR $pr" >&2
	echo "run=false"
	exit 0
fi

# Exact, whole-line match: real-eks-gpu is not real-eks.
if grep -qxF -- "$label" <<<"$labels"; then
	echo "run=true"
else
	echo "run=false"
fi
