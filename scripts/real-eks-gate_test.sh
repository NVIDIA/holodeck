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

# Tests for real-eks-gate.sh. A PATH-shim `gh` stub serves canned PR labels
# and records every call; no GitHub call is ever made.

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SUBJECT="$SCRIPT_DIR/real-eks-gate.sh"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

mkdir -p "$WORK/bin"
cat >"$WORK/bin/gh" <<'STUB'
#!/usr/bin/env bash
# Fake gh. Appends its arguments to $FIXTURES/calls, then serves
# $FIXTURES/labels (one label name per line, as --jq '.labels[].name'
# prints them). $FIXTURES/labels.rc makes the call fail with the rc it
# holds. Any call whose shape differs from the production call is rejected
# with rc 97.
set -euo pipefail
args="$*"
printf '%s\n' "$args" >>"$FIXTURES/calls"
case "$args" in
"pr view 123 --repo NVIDIA/holodeck --json labels --jq .labels[].name") ;;
*)
	echo "gh stub: unexpected call: $args" >&2
	exit 97
	;;
esac
if [[ -f "$FIXTURES/labels.rc" ]]; then
	echo "gh stub: simulated failure" >&2
	exit "$(cat "$FIXTURES/labels.rc")"
fi
if [[ ! -f "$FIXTURES/labels" ]]; then
	echo "gh stub: no fixture $FIXTURES/labels" >&2
	exit 98
fi
cat "$FIXTURES/labels"
STUB
chmod +x "$WORK/bin/gh"

if [[ "$(PATH="$WORK/bin:$PATH" command -v gh)" != "$WORK/bin/gh" ]]; then
	echo "FATAL: gh stub is not first on PATH" >&2
	exit 1
fi

pass=0
fail=0
rc=0
FIX=""

new_fixtures() {
	FIX=$(mktemp -d "$WORK/fix.XXXXXX")
}

# labels <name>...: the PR's label names, one per line.
labels() {
	printf '%s\n' "$@" >"$FIX/labels"
}

# fail_gh <rc>: the gh call exits <rc>.
fail_gh() {
	echo "$1" >"$FIX/labels.rc"
}

# run <ref>: runs the gate for GITHUB_REF_NAME=<ref> with the stub first on
# PATH and no usable GitHub credentials or gh config.
run() {
	rc=0
	env -u GH_TOKEN -u GITHUB_TOKEN -u GH_REPO \
		GH_CONFIG_DIR="$WORK/gh-config" \
		GITHUB_REPOSITORY=NVIDIA/holodeck GITHUB_REF_NAME="$1" \
		FIXTURES="$FIX" PATH="$WORK/bin:$PATH" \
		bash "$SUBJECT" >"$WORK/out" 2>"$WORK/err" || rc=$?
}

# check <name> <want-stdout> <want-stderr-line> <want-gh-calls>
#   The gate must exit 0 and print exactly <want-stdout> plus one newline.
#   want-stderr-line "" means stderr must be empty; otherwise that exact line
#   must appear on stderr. want-gh-calls is the exact number of gh calls.
check() {
	local name=$1 want_out=$2 want_err=$3 want_calls=$4 ok=1 calls=0
	if [[ -f "$FIX/calls" ]]; then
		calls=$(wc -l <"$FIX/calls" | tr -d ' ')
	fi
	if [[ $rc -ne 0 ]]; then ok=0; fi
	if ! cmp -s "$WORK/out" <(printf '%s\n' "$want_out"); then ok=0; fi
	if [[ -z $want_err ]]; then
		if [[ -s "$WORK/err" ]]; then ok=0; fi
	else
		if ! grep -qxF -- "$want_err" "$WORK/err"; then ok=0; fi
	fi
	if [[ $calls -ne $want_calls ]]; then ok=0; fi
	if [[ $ok -eq 1 ]]; then
		echo "PASS $name (rc=$rc)"
		pass=$((pass + 1))
	else
		echo "FAIL $name: rc=$rc want 0; stdout='$(cat "$WORK/out")' want '$want_out'; gh calls=$calls want $want_calls"
		sed 's/^/    stderr: /' "$WORK/err"
		fail=$((fail + 1))
	fi
}

# A push to a branch that is not pull-request/<N> never runs and asks gh
# nothing.
new_fixtures
labels real-eks
run main
check non_pr_ref "run=false" "" 0

# A PR carrying the real-eks label among others runs.
new_fixtures
labels bug real-eks
run pull-request/123
check pr_with_label "run=true" "" 1

# A PR without the label does not run.
new_fixtures
labels bug
run pull-request/123
check pr_without_label "run=false" "" 1

# Only the exact label name counts, not a label that contains it.
new_fixtures
labels real-eks-gpu
run pull-request/123
check similar_label "run=false" "" 1

# gh fails: do not run, warn, still exit 0.
new_fixtures
labels real-eks
fail_gh 1
run pull-request/123
check gh_fails "run=false" "::warning::real-eks gate: gh pr view failed for PR 123" 1

# A pull-request/ ref whose suffix is not a number never reaches gh.
new_fixtures
labels real-eks
run pull-request/abc
check bad_pr_number "run=false" "real-eks gate: not a PR number: abc" 0

echo "passed=$pass failed=$fail"
if [[ $fail -ne 0 ]]; then
	exit 1
fi
