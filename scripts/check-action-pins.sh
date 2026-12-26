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

# Fail when a workflow or action file references an external action by
# anything but a full commit SHA and its exact version in a comment:
#
#   uses: owner/repo@<40 hex digits> # v1.2.3
#
# Dependabot updates the comment with the SHA only when it is the exact
# version. Two other forms pass: a path in this repository (./...), and
# NVIDIA/holodeck@main, because the weekly integration job tests main.

set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

key="(^|[^[:alnum:]_-])uses['\"]?[[:space:]]*:"
pin='[[:alnum:]_./-]+@[0-9a-f]{40} # v?[0-9]+(\.[0-9]+)+'
allowed="^[^:]+:[0-9]+:[[:space:]]*(- )?uses: (\./[^[:space:]]+|NVIDIA/holodeck@main|$pin)\$"

refs=$(git grep -nE -e "$key" --and --not -e '^[[:space:]]*#' -- \
	'.github/*.yml' '.github/*.yaml' '*action.yml' '*action.yaml' ':!vendor') || {
	echo "::error::Found no action reference to check"
	exit 1
}
# Status 1 from grep means that every line is allowed.
unpinned=$(grep -vE "$allowed" <<<"$refs") || [ $? -eq 1 ]

if [ -n "$unpinned" ]; then
	echo "::error::Pin each action to a commit SHA: uses: owner/repo@<40 hex digits> # v1.2.3"
	echo "$unpinned"
	exit 1
fi
echo "$(wc -l <<<"$refs") action references checked"
