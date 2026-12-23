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

package templates

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// gitFixture is a bare repository whose main branch has commit A, tagged
// v1, followed by commit B. Each commit writes its name to the file
// "version".
type gitFixture struct {
	bare string
	url  string
	a, b string
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // test drives git on its own fixture
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@example.com",
		"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func newGitFixture(t *testing.T) gitFixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	f := gitFixture{bare: filepath.Join(root, "origin.git")}
	f.url = "file://" + f.bare
	work := filepath.Join(root, "work")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", f.bare)
	runGit(t, root, "init", "-q", "-b", "main", work)
	for _, name := range []string{"A", "B"} {
		require.NoError(t, os.WriteFile(filepath.Join(work, "version"), []byte(name+"\n"), 0o600))
		runGit(t, work, "add", "version")
		runGit(t, work, "commit", "-q", "-m", name)
		sha := runGit(t, work, "rev-parse", "HEAD")
		if name == "A" {
			f.a = sha
			runGit(t, work, "tag", "v1")
		} else {
			f.b = sha
		}
	}
	runGit(t, work, "push", "-q", f.bare, "main", "v1")
	return f
}

// moveRef points ref in the fixture at sha, as a force-pushed tag or
// branch would.
func (f gitFixture) moveRef(t *testing.T, ref, sha string) {
	t.Helper()
	runGit(t, f.bare, "update-ref", ref, sha)
}

// scriptLines returns the lines of script from the first line that starts
// with from up to, not including, the next line that starts with to.
func scriptLines(t *testing.T, script, from, to string) string {
	t.Helper()
	lines := strings.Split(script, "\n")
	start := -1
	for i, l := range lines {
		if start < 0 && strings.HasPrefix(l, from) {
			start = i
			continue
		}
		if start >= 0 && strings.HasPrefix(l, to) {
			return strings.Join(lines[start:i], "\n") + "\n"
		}
	}
	t.Fatalf("script has no lines from %q to %q", from, to)
	return ""
}

// optionalShellFunc returns the definition of name, or "" when the script
// does not define it, so a fragment can run against templates that predate
// the function.
func optionalShellFunc(t *testing.T, script, name string) string {
	t.Helper()
	if !strings.Contains(script, "\n"+name+"() {\n") {
		return ""
	}
	return extractShellFunc(t, script, name)
}

func renderContainerdTemplate(t *testing.T, c *Containerd) string {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, c.Execute(&buf, v1alpha1.Environment{}))
	return buf.String()
}

const gitHarness = `
COMPONENT=containerd
holodeck_retry() { shift 2; "$@"; }
`

func TestContainerdGitTemplate_BuildsResolvedCommitAfterTagMoves(t *testing.T) {
	f := newGitFixture(t)
	script := renderContainerdTemplate(t, &Containerd{
		Source:       "git",
		GitRepo:      f.url,
		GitRef:       "v1",
		GitCommit:    f.a[:8],
		GitCommitSHA: f.a,
	})
	assert.Contains(t, script, `GIT_COMMIT_SHA="`+f.a+`"`)

	// The tag moves after holodeck resolved and recorded commit A.
	f.moveRef(t, "refs/tags/v1", f.b)

	var header []string
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(l, "GIT_") {
			header = append(header, l)
		}
	}
	section := scriptLines(t, script, `holodeck_progress "$COMPONENT" 3 6`, `holodeck_progress "$COMPONENT" 4 6`)
	dir := t.TempDir()
	res := runShell(t, dir, []string{"TMPDIR=" + dir}, gitHarness+
		optionalShellFunc(t, script, "holodeck_git_checkout_commit")+
		strings.Join(header, "\n")+"\n"+section+
		`printf 'HEAD %s\n' "$(git rev-parse HEAD)"; printf 'version %s\n' "$(cat version)"`)

	require.Equal(t, 0, res.Code, res.Output)
	assert.Contains(t, res.Output, "HEAD "+f.a+"\n", "the git source must build the recorded commit")
	assert.Contains(t, res.Output, "version A\n")
}

func TestContainerdLatestTemplate_BuildsResolvedCommitAfterBranchMoves(t *testing.T) {
	f := newGitFixture(t)
	f.moveRef(t, "refs/heads/main", f.a)
	script := renderContainerdTemplate(t, &Containerd{
		Source:      "latest",
		GitRepo:     f.url,
		TrackBranch: "main",
	})

	resolve := scriptLines(t, script, `if ! LATEST_COMMIT=$(git ls-remote`, `holodeck_log "INFO" "$COMPONENT" "Tracking`)
	clone := scriptLines(t, script, `holodeck_progress "$COMPONENT" 3 6`, `holodeck_progress "$COMPONENT" 4 6`)
	// git moves main to commit B right after ls-remote resolved it.
	moveAfterResolve := `
git() {
    command git "$@"
    local rc=$?
    if [[ "$1" == "ls-remote" ]]; then command git --git-dir "$BARE" update-ref refs/heads/main "$MOVED_TO"; fi
    return $rc
}
`
	dir := t.TempDir()
	res := runShell(t, dir, []string{"TMPDIR=" + dir, "BARE=" + f.bare, "MOVED_TO=" + f.b},
		gitHarness+moveAfterResolve+
			optionalShellFunc(t, script, "holodeck_git_checkout_commit")+
			"GIT_REPO=\""+f.url+"\"\nTRACK_BRANCH=main\n"+resolve+clone+
			`printf 'HEAD %s\n' "$(git rev-parse HEAD)"; printf 'version %s\n' "$(cat version)"`)

	require.Equal(t, 0, res.Code, res.Output)
	assert.Contains(t, res.Output, "HEAD "+f.a+"\n", "the latest source must build the commit it resolved")
	assert.Contains(t, res.Output, "version A\n")
}

func TestHolodeckGitCheckoutCommit(t *testing.T) {
	f := newGitFixture(t)
	f.moveRef(t, "refs/tags/v1", f.b)
	fn := extractShellFunc(t, renderContainerdTemplate(t, &Containerd{Source: "git", GitCommitSHA: f.a}),
		"holodeck_git_checkout_commit")
	const unknown = "0123456789abcdef0123456789abcdef01234567"

	tests := []struct {
		name        string
		sha         string
		checkoutTo  string
		wantCode    int
		wantHead    string
		wantMessage string
	}{
		{name: "recorded commit", sha: f.a, wantHead: f.a},
		{
			name:        "no resolved commit",
			sha:         "",
			wantCode:    2,
			wantMessage: "[ERROR] [containerd] No resolved commit to build from " + f.url + ": ''\n",
		},
		{
			name:        "short commit",
			sha:         f.a[:8],
			wantCode:    2,
			wantMessage: "[ERROR] [containerd] No resolved commit to build from " + f.url + ": '" + f.a[:8] + "'\n",
		},
		{
			name:        "commit missing from the repository",
			sha:         unknown,
			wantCode:    3,
			wantMessage: "[ERROR] [containerd] Failed to fetch commit " + unknown + " from " + f.url + "\n",
		},
		{
			name:        "checkout lands on another commit",
			sha:         f.a,
			checkoutTo:  f.b,
			wantCode:    5,
			wantMessage: "[ERROR] [containerd] Checked out " + f.b + " from " + f.url + ", expected " + f.a + "\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src")
			// CHECKOUT_TO stands in for a checkout that ends on another
			// commit, so the test can reach the final check.
			wrapper := `
git() {
    if [[ -n "${CHECKOUT_TO:-}" && " $* " == *" checkout "* ]]; then
        command git -C "$SRC" fetch -q --depth 1 origin "$CHECKOUT_TO"
        command git -C "$SRC" checkout -q --detach "$CHECKOUT_TO"
        return
    fi
    command git "$@"
}
`
			res := runShell(t, dir, []string{"SRC=" + src, "CHECKOUT_TO=" + tt.checkoutTo},
				gitHarness+wrapper+fn+
					`holodeck_git_checkout_commit "`+f.url+`" "`+tt.sha+`" "$SRC"`+"\n"+
					`printf 'HEAD %s\n' "$(command git -C "$SRC" rev-parse HEAD)"`)

			assert.Equal(t, tt.wantCode, res.Code, res.Output)
			if tt.wantHead != "" {
				assert.Contains(t, res.Output, "HEAD "+tt.wantHead+"\n")
			}
			if tt.wantMessage != "" {
				// The upload-pack process of the file:// remote may write its
				// own error after the script's last line, so the message is
				// matched as a whole line and the script must stop there.
				assert.Regexp(t, "(?m)^"+regexp.QuoteMeta(strings.TrimSuffix(tt.wantMessage, "\n"))+"$", res.Output)
				assert.NotRegexp(t, "(?m)^HEAD [0-9a-f]{40}$", res.Output, "the script must stop at the error")
			}
		})
	}
}

// TestContainerdExecute_ChecksResolvedFullCommit checks that the git
// template renders the resolved full SHA only when it is a full lowercase
// SHA. An empty SHA is left to holodeck_git_checkout_commit, which stops
// before any fetch.
func TestContainerdExecute_ChecksResolvedFullCommit(t *testing.T) {
	const sha = "1c4457e00facac03ce1d75f7b6777a7a851e5c41"
	tests := []struct {
		name    string
		fullSHA string
		wantErr string
	}{
		{name: "full SHA", fullSHA: sha},
		{name: "no SHA", fullSHA: ""},
		{
			name:    "short SHA",
			fullSHA: "1c4457e0",
			wantErr: `containerd: resolved commit "1c4457e0" is not a 40-digit lowercase hex SHA`,
		},
		{
			name:    "upper-case SHA",
			fullSHA: strings.ToUpper(sha),
			wantErr: `containerd: resolved commit "1C4457E00FACAC03CE1D75F7B6777A7A851E5C41" is not a 40-digit lowercase hex SHA`,
		},
		{
			name:    "shell syntax",
			fullSHA: `1c4457e0"; touch /tmp/x; "`,
			wantErr: `containerd: resolved commit "1c4457e0\"; touch /tmp/x; \"" is not a 40-digit lowercase hex SHA`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Containerd{
				Source:       "git",
				GitRepo:      "https://github.com/containerd/containerd.git",
				GitRef:       "v2.2.0",
				GitCommit:    "1c4457e0",
				GitCommitSHA: tt.fullSHA,
			}
			var buf bytes.Buffer
			err := c.Execute(&buf, v1alpha1.Environment{})
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				assert.Empty(t, buf.String())
				return
			}
			require.NoError(t, err)
			assert.Contains(t, buf.String(), "\nGIT_COMMIT_SHA=\""+tt.fullSHA+"\"\n")
		})
	}
}
