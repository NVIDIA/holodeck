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

package skill

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const externalText = "External instructions.\n"

func testSkill() Skill {
	return Skill{Name: "demo", Description: "Demo skill.", Body: "Demo body."}
}

func nonInteractive() InstallOptions {
	return InstallOptions{
		Stdin:  strings.NewReader(""),
		Stdout: io.Discard,
		Stderr: io.Discard,
		IsTTY:  func() bool { return false },
	}
}

// newProject creates a project directory and a sibling directory outside
// it, makes the project the working directory, and returns both paths.
func newProject(t *testing.T) (project, outside string) {
	t.Helper()
	base := t.TempDir()
	project = filepath.Join(base, "project")
	outside = filepath.Join(base, "outside")
	require.NoError(t, os.Mkdir(project, 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(outside, "linked-dir"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "instructions.md"), []byte(externalText), 0o640)) // #nosec G306 -- usual mode of a shared project file
	require.NoError(t, os.WriteFile(filepath.Join(outside, "linked-dir", "keep.txt"), []byte("keep\n"), 0o600))
	t.Chdir(project)
	return project, outside
}

type treeEntry struct {
	Mode   fs.FileMode
	SHA256 string
	Target string
}

// snapshotTree records the type, permissions, content hash and link target
// of every entry under dir without following symbolic links.
func snapshotTree(t *testing.T, dir string) map[string]treeEntry {
	t.Helper()
	tree := map[string]treeEntry{}
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		entry := treeEntry{Mode: info.Mode()}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			entry.Target, err = os.Readlink(path)
		case info.Mode().IsRegular():
			var data []byte
			data, err = os.ReadFile(path) // #nosec G304 G122 -- path is under t.TempDir()
			sum := sha256.Sum256(data)
			entry.SHA256 = hex.EncodeToString(sum[:])
		}
		if err != nil {
			return err
		}
		tree[rel] = entry
		return nil
	})
	require.NoError(t, err)
	return tree
}

// assertNoRegularFileContains fails if any regular file under dir holds text.
func assertNoRegularFileContains(t *testing.T, dir, text string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path) // #nosec G304 G122 -- path is under t.TempDir()
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(text)) {
			t.Errorf("%s holds %q copied from outside the project:\n%s", path, text, data)
		}
		return nil
	})
	require.NoError(t, err)
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- path is under t.TempDir()
	require.NoError(t, err)
	return string(data)
}

// layout lists project entries to create before an install. In a link
// target, {project} and {outside} stand for the absolute fixture paths.
type layout struct {
	dirs  []string
	files map[string]string
	links map[string]string
}

func (l layout) create(t *testing.T, project, outside string) {
	t.Helper()
	for _, dir := range l.dirs {
		require.NoError(t, os.MkdirAll(dir, 0o750))
	}
	for name, content := range l.files {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o750))
		require.NoError(t, os.WriteFile(name, []byte(content), 0o644)) // #nosec G306 -- usual mode of a shared project file
	}
	for name, target := range l.links {
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o750))
		require.NoError(t, os.Symlink(expand(target, project, outside), name))
	}
}

func expand(s, project, outside string) string {
	return strings.NewReplacer("{project}", project, "{outside}", outside).Replace(s)
}

func TestInstall_ProjectRefusesLink(t *testing.T) {
	const (
		leaves = ", which leaves the project directory; point the link at a path inside the project" +
			" or replace it with a regular file or directory, then rerun"
		absolute = "; use a relative link to a path inside the project, then rerun"
		dangling = ", which does not exist; create the target or remove the link, then rerun"
		loop     = " passes through more than 40 symbolic links, which usually means a loop;" +
			" point the link at a path inside the project that is not a link, then rerun"
	)
	skillFile := filepath.Join(".claude", "skills", "demo", "SKILL.md")
	tests := []struct {
		name     string
		renderer Renderer
		layout   layout
		wantErr  string
	}{
		{
			name:     "codex file link leaves the project",
			renderer: NewCodexRenderer(),
			layout:   layout{links: map[string]string{"AGENTS.md": "../outside/instructions.md"}},
			wantErr:  "AGENTS.md links to ../outside/instructions.md" + leaves,
		},
		{
			name:     "gemini file link leaves the project",
			renderer: NewGeminiRenderer(),
			layout:   layout{links: map[string]string{"GEMINI.md": "../outside/instructions.md"}},
			wantErr:  "GEMINI.md links to ../outside/instructions.md" + leaves,
		},
		{
			name:     "claude directory link leaves the project",
			renderer: NewClaudeRenderer(),
			layout:   layout{links: map[string]string{".claude": "../outside/linked-dir"}},
			wantErr:  ".claude links to ../outside/linked-dir" + leaves,
		},
		{
			name:     "cursor nested directory link leaves the project",
			renderer: NewCursorRenderer(),
			layout:   layout{links: map[string]string{".cursor/rules": "../../outside/linked-dir"}},
			wantErr:  ".cursor/rules links to ../../outside/linked-dir" + leaves,
		},
		{
			name:     "claude skill file link leaves the project",
			renderer: NewClaudeRenderer(),
			layout:   layout{links: map[string]string{skillFile: "../../../../outside/instructions.md"}},
			wantErr:  skillFile + " links to ../../../../outside/instructions.md" + leaves,
		},
		{
			name:     "second link of a chain leaves the project",
			renderer: NewCodexRenderer(),
			layout: layout{links: map[string]string{
				"AGENTS.md":     "docs/rules.md",
				"docs/rules.md": "../../outside/instructions.md",
			}},
			wantErr: "docs/rules.md links to ../../outside/instructions.md" + leaves,
		},
		{
			name:     "link leaves the project and comes back",
			renderer: NewCodexRenderer(),
			layout: layout{
				files: map[string]string{"CLAUDE.md": "# Shared rules\n"},
				links: map[string]string{"AGENTS.md": "../project/CLAUDE.md"},
			},
			wantErr: "AGENTS.md links to ../project/CLAUDE.md" + leaves,
		},
		{
			name:     "absolute link to a file outside",
			renderer: NewCodexRenderer(),
			layout:   layout{links: map[string]string{"AGENTS.md": "{outside}/instructions.md"}},
			wantErr:  "AGENTS.md links to the absolute path {outside}/instructions.md" + absolute,
		},
		{
			name:     "absolute link to a file inside",
			renderer: NewCodexRenderer(),
			layout: layout{
				files: map[string]string{"CLAUDE.md": "# Shared rules\n"},
				links: map[string]string{"AGENTS.md": "{project}/CLAUDE.md"},
			},
			wantErr: "AGENTS.md links to the absolute path {project}/CLAUDE.md" + absolute,
		},
		{
			name:     "dangling file link",
			renderer: NewCodexRenderer(),
			layout:   layout{links: map[string]string{"AGENTS.md": "CLAUDE.md"}},
			wantErr:  "AGENTS.md links to CLAUDE.md" + dangling,
		},
		{
			name:     "dangling directory link",
			renderer: NewClaudeRenderer(),
			layout:   layout{links: map[string]string{".claude": ".agents"}},
			wantErr:  ".claude links to .agents" + dangling,
		},
		{
			name:     "file link to itself",
			renderer: NewCodexRenderer(),
			layout:   layout{links: map[string]string{"AGENTS.md": "AGENTS.md"}},
			wantErr:  "AGENTS.md" + loop,
		},
		{
			name:     "directory links in a loop",
			renderer: NewClaudeRenderer(),
			layout:   layout{links: map[string]string{".claude": ".agents", ".agents": ".claude"}},
			wantErr:  skillFile + loop,
		},
		{
			name:     "file link to a directory",
			renderer: NewCodexRenderer(),
			layout:   layout{dirs: []string{"docs"}, links: map[string]string{"AGENTS.md": "docs"}},
			wantErr: "AGENTS.md resolves to docs, which is not a regular file;" +
				" point the link at a regular file inside the project, then rerun",
		},
		{
			name:     "file link to the project directory",
			renderer: NewCodexRenderer(),
			layout:   layout{dirs: []string{"docs"}, links: map[string]string{"AGENTS.md": "docs/.."}},
			wantErr: "AGENTS.md resolves to ., which is not a regular file;" +
				" point the link at a regular file inside the project, then rerun",
		},
		{
			name:     "directory link to a file",
			renderer: NewClaudeRenderer(),
			layout: layout{
				files: map[string]string{"notes.txt": "notes\n"},
				links: map[string]string{".claude": "notes.txt"},
			},
			wantErr: ".claude links to notes.txt, which is not a directory;" +
				" point the link at a directory inside the project, then rerun",
		},
		{
			name:     "file in place of a directory",
			renderer: NewClaudeRenderer(),
			layout:   layout{files: map[string]string{".claude": "notes\n"}},
			wantErr:  ".claude is not a directory; move it aside, then rerun",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			project, outside := newProject(t)
			tc.layout.create(t, project, outside)
			beforeProject := snapshotTree(t, project)
			beforeOutside := snapshotTree(t, outside)

			opts := nonInteractive()
			opts.Force = true
			_, err := Install(tc.renderer, testSkill(), opts)

			assert.EqualError(t, err, expand(tc.wantErr, project, outside))
			assert.Equal(t, beforeProject, snapshotTree(t, project), "project tree changed")
			assert.Equal(t, beforeOutside, snapshotTree(t, outside), "tree outside the project changed")
			assertNoRegularFileContains(t, project, externalText)
		})
	}
}

func TestInstall_ProjectFollowsLinkInside(t *testing.T) {
	const rules = "# Shared rules\n"
	section := renderSection(testSkill())
	claude, err := NewClaudeRenderer().Render(testSkill())
	require.NoError(t, err)
	cursor, err := NewCursorRenderer().Render(testSkill())
	require.NoError(t, err)
	tests := []struct {
		name     string
		renderer Renderer
		layout   layout
		target   string   // file the install must write
		created  []string // entries the install may add
		want     string
	}{
		{
			name:     "codex file link",
			renderer: NewCodexRenderer(),
			layout: layout{
				files: map[string]string{"CLAUDE.md": rules},
				links: map[string]string{"AGENTS.md": "CLAUDE.md"},
			},
			target: "CLAUDE.md",
			want:   rules + "\n" + section,
		},
		{
			name:     "gemini chain of file links",
			renderer: NewGeminiRenderer(),
			layout: layout{
				files: map[string]string{"docs/shared/rules.md": rules},
				links: map[string]string{
					"GEMINI.md":     "AGENTS.md",
					"AGENTS.md":     "docs/rules.md",
					"docs/rules.md": "./shared/rules.md",
				},
			},
			target: "docs/shared/rules.md",
			want:   rules + "\n" + section,
		},
		{
			name:     "codex file link through a linked directory",
			renderer: NewCodexRenderer(),
			layout: layout{
				files: map[string]string{"a/b/rules.md": rules, "a/top.md": "top\n"},
				links: map[string]string{"short": "a/b", "AGENTS.md": "short/../top.md"},
			},
			target: "a/top.md",
			want:   "top\n\n" + section,
		},
		{
			name:     "claude directory link",
			renderer: NewClaudeRenderer(),
			layout:   layout{dirs: []string{".agents"}, links: map[string]string{".claude": ".agents"}},
			target:   ".agents/skills/demo/SKILL.md",
			created:  []string{".agents/skills", ".agents/skills/demo", ".agents/skills/demo/SKILL.md"},
			want:     string(claude),
		},
		{
			name:     "cursor nested directory link",
			renderer: NewCursorRenderer(),
			layout: layout{
				dirs:  []string{".agents/rules"},
				links: map[string]string{".cursor/rules": "../.agents/rules"},
			},
			target:  ".agents/rules/demo.mdc",
			created: []string{".agents/rules/demo.mdc"},
			want:    string(cursor),
		},
		{
			name:     "claude skill file link with force",
			renderer: NewClaudeRenderer(),
			layout: layout{
				files: map[string]string{"shared/demo/SKILL.md": "old\n"},
				links: map[string]string{".claude/skills/demo/SKILL.md": "../../../shared/demo/SKILL.md"},
			},
			target: "shared/demo/SKILL.md",
			want:   string(claude),
		},
		{
			name:     "cursor rule file link with force",
			renderer: NewCursorRenderer(),
			layout: layout{
				files: map[string]string{"shared/demo.mdc": "old\n"},
				links: map[string]string{".cursor/rules/demo.mdc": "../../shared/demo.mdc"},
			},
			target: "shared/demo.mdc",
			want:   string(cursor),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			project, outside := newProject(t)
			tc.layout.create(t, project, outside)
			before := snapshotTree(t, project)
			beforeOutside := snapshotTree(t, outside)
			opts := nonInteractive()
			opts.Force = true

			for attempt := 1; attempt <= 2; attempt++ {
				path, err := Install(tc.renderer, testSkill(), opts)
				require.NoErrorf(t, err, "install attempt %d", attempt)
				assert.Equal(t, tc.target, path)
				assert.Equalf(t, tc.want, readFile(t, tc.target), "install attempt %d", attempt)
			}

			after := snapshotTree(t, project)
			assert.True(t, after[tc.target].Mode.IsRegular(), "mode = %v, want regular file", after[tc.target].Mode)
			for name := range tc.layout.links {
				assert.Equalf(t, before[name], after[name], "link %s changed", name)
			}
			for _, name := range append(tc.created, tc.target) {
				delete(before, name)
				delete(after, name)
			}
			assert.Equal(t, before, after, "entries other than the target changed")
			assert.Equal(t, beforeOutside, snapshotTree(t, outside), "tree outside the project changed")
		})
	}
}

func TestInstall_ProjectOverwriteCheckUsesLinkTarget(t *testing.T) {
	skillFile := filepath.Join(".claude", "skills", "demo", "SKILL.md")
	shown := skillFile + " (resolves to shared/demo/SKILL.md)"
	tests := []struct {
		name       string
		answer     string // empty means no terminal
		wantErr    string
		wantPrompt string
	}{
		{name: "no terminal", wantErr: shown + " exists; pass --force to overwrite"},
		{
			name:       "declined at the prompt",
			answer:     "n\n",
			wantErr:    "aborted; " + shown + " left unchanged",
			wantPrompt: "overwrite " + shown + "? [y/N] ",
		},
		{name: "accepted at the prompt", answer: "y\n", wantPrompt: "overwrite " + shown + "? [y/N] "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			project, outside := newProject(t)
			layout{
				files: map[string]string{"shared/demo/SKILL.md": "old\n"},
				links: map[string]string{skillFile: "../../../shared/demo/SKILL.md"},
			}.create(t, project, outside)
			before := snapshotTree(t, project)

			var prompt bytes.Buffer
			opts := nonInteractive()
			opts.Stdin = strings.NewReader(tc.answer)
			opts.Stdout = &prompt
			opts.IsTTY = func() bool { return tc.answer != "" }
			_, err := Install(NewClaudeRenderer(), testSkill(), opts)

			assert.Equal(t, tc.wantPrompt, prompt.String())
			if tc.wantErr == "" {
				require.NoError(t, err)
				want, err := NewClaudeRenderer().Render(testSkill())
				require.NoError(t, err)
				assert.Equal(t, string(want), readFile(t, "shared/demo/SKILL.md"))
				return
			}
			assert.EqualError(t, err, tc.wantErr)
			assert.Equal(t, before, snapshotTree(t, project), "project tree changed")
		})
	}
}

func TestInstall_AgentsWithSameTargetShareOneSection(t *testing.T) {
	project, outside := newProject(t)
	layout{
		files: map[string]string{"CLAUDE.md": "# Shared rules\n"},
		links: map[string]string{"AGENTS.md": "CLAUDE.md", "GEMINI.md": "AGENTS.md"},
	}.create(t, project, outside)

	for _, r := range []Renderer{NewCodexRenderer(), NewGeminiRenderer()} {
		path, err := Install(r, testSkill(), nonInteractive())
		require.NoError(t, err)
		assert.Equal(t, "CLAUDE.md", path)
	}

	assert.Equal(t, "# Shared rules\n\n"+renderSection(testSkill()), readFile(t, "CLAUDE.md"))
}

func TestInstall_MalformedMarkersNameLinkTarget(t *testing.T) {
	project, outside := newProject(t)
	layout{
		files: map[string]string{"CLAUDE.md": "<!-- BEGIN holodeck-skill:demo -->\nKeep this policy text.\n"},
		links: map[string]string{"AGENTS.md": "CLAUDE.md"},
	}.create(t, project, outside)
	before := snapshotTree(t, project)

	_, err := Install(NewCodexRenderer(), testSkill(), nonInteractive())

	assert.EqualError(t, err, "CLAUDE.md: found 1 BEGIN and 0 END markers for skill demo; edit the file so"+
		" skill demo has one BEGIN marker followed by one END marker, or remove the stray markers, then rerun")
	assert.Equal(t, before, snapshotTree(t, project), "project tree changed")
}

// TestInstall_ProjectSwapAtPrompt changes the install path while the
// overwrite prompt waits, which is after the path check and before the
// write. The user approved one file, so no other file may change.
func TestInstall_ProjectSwapAtPrompt(t *testing.T) {
	const changed = " changed during the install; nothing was written, so check the path and rerun"
	skillFile := ".claude/skills/demo/SKILL.md"
	tests := []struct {
		name    string
		layout  layout
		swap    func(t *testing.T)
		wantErr string
	}{
		{
			name:   "file becomes a link inside the project",
			layout: layout{files: map[string]string{skillFile: "old\n", "shared/demo.md": "shared\n"}},
			swap: func(t *testing.T) {
				require.NoError(t, os.Remove(skillFile))
				require.NoError(t, os.Symlink("../../../shared/demo.md", skillFile))
			},
			wantErr: skillFile + changed,
		},
		{
			name:   "file becomes a link to a file beside it",
			layout: layout{files: map[string]string{skillFile: "old\n", ".claude/skills/demo/notes.md": "notes\n"}},
			swap: func(t *testing.T) {
				require.NoError(t, os.Remove(skillFile))
				require.NoError(t, os.Symlink("notes.md", skillFile))
			},
			wantErr: skillFile + changed,
		},
		{
			name:   "directory becomes a link inside the project",
			layout: layout{files: map[string]string{skillFile: "old\n", "team/skills/demo/SKILL.md": "team\n"}},
			swap: func(t *testing.T) {
				require.NoError(t, os.Rename(".claude", ".claude.parked"))
				require.NoError(t, os.Symlink("team", ".claude"))
			},
			wantErr: skillFile + changed,
		},
		{
			name:   "directory is replaced by another directory",
			layout: layout{files: map[string]string{skillFile: "old\n", "team/skills/demo/SKILL.md": "team\n"}},
			swap: func(t *testing.T) {
				require.NoError(t, os.Rename(".claude", ".claude.parked"))
				require.NoError(t, os.Rename("team", ".claude"))
			},
			wantErr: skillFile + changed,
		},
		{
			name: "directory becomes a link that leaves the project",
			layout: layout{
				files: map[string]string{".agents/skills/demo/SKILL.md": "old\n"},
				links: map[string]string{".claude": ".agents"},
			},
			swap: func(t *testing.T) {
				require.NoError(t, os.Rename(".agents", ".agents.parked"))
				require.NoError(t, os.Symlink("../outside/linked-dir", ".agents"))
			},
			wantErr: ".agents links to ../outside/linked-dir, which leaves the project directory; point the link at a path" +
				" inside the project or replace it with a regular file or directory, then rerun",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			project, outside := newProject(t)
			tc.layout.create(t, project, outside)
			require.NoError(t, os.MkdirAll(filepath.Join(outside, "linked-dir", "skills", "demo"), 0o750))
			beforeOutside := snapshotTree(t, outside)
			var swapped map[string]treeEntry

			opts := nonInteractive()
			opts.Stdin = strings.NewReader("y\n")
			opts.IsTTY = func() bool {
				tc.swap(t)
				swapped = snapshotTree(t, project)
				return true
			}
			_, err := Install(NewClaudeRenderer(), testSkill(), opts)

			assert.EqualError(t, err, tc.wantErr)
			assert.Equal(t, swapped, snapshotTree(t, project), "install changed the project after the swap")
			assert.Equal(t, beforeOutside, snapshotTree(t, outside), "tree outside the project changed")
		})
	}
}

// hookRenderer runs hook each time Install asks for the file kind. Install
// asks before it checks the path for the second time, and again between
// that check and the write.
type hookRenderer struct {
	Renderer
	hook func()
}

func (h hookRenderer) SingleFile() bool {
	h.hook()
	return h.Renderer.SingleFile()
}

// TestInstall_ProjectSwapAroundCheck replaces a directory on the install
// path with a link to another one, just before or just after the last
// path check. It needs no second CPU, unlike the concurrent test.
func TestInstall_ProjectSwapAroundCheck(t *testing.T) {
	const (
		rulesA = "# Rules A\n"
		rulesB = "# Rules B\n"
	)
	claude, err := NewClaudeRenderer().Render(testSkill())
	require.NoError(t, err)
	agents := []struct {
		renderer Renderer
		dest     string
		link     map[string]string
		swapped  string // directory that the swap replaces
		file     string // install target below that directory
		want     string // content of the target after an install
	}{
		{
			renderer: NewClaudeRenderer(),
			dest:     ".claude/skills/demo/SKILL.md",
			swapped:  ".claude",
			file:     "skills/demo/SKILL.md",
			want:     string(claude),
		},
		{
			renderer: NewCodexRenderer(),
			dest:     "AGENTS.md",
			link:     map[string]string{"AGENTS.md": "docs/instructions.md"},
			swapped:  "docs",
			file:     "instructions.md",
			want:     rulesA + "\n" + renderSection(testSkill()),
		},
	}
	for _, agent := range agents {
		for i, when := range []string{"before the check", "after the check"} {
			t.Run(agent.renderer.AgentName()+" "+when, func(t *testing.T) {
				project, outside := newProject(t)
				fileA := filepath.Join(agent.swapped, agent.file)
				fileB := filepath.Join("team", agent.file)
				layout{files: map[string]string{fileA: rulesA, fileB: rulesB}, links: agent.link}.create(t, project, outside)
				parkedA := filepath.Join("parked", agent.file)

				calls := 0
				r := hookRenderer{Renderer: agent.renderer, hook: func() {
					if calls++; calls == i+1 {
						require.NoError(t, os.Rename(agent.swapped, "parked"))
						require.NoError(t, os.Symlink("team", agent.swapped))
					}
				}}
				opts := nonInteractive()
				opts.Force = true
				_, err := Install(r, testSkill(), opts)

				wantA := agent.want
				if i == 0 {
					wantA = rulesA
					require.EqualError(t, err, agent.dest+" changed during the install; nothing was written,"+
						" so check the path and rerun")
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, wantA, readFile(t, parkedA), "file in the directory that the install opened")
				assert.Equal(t, rulesB, readFile(t, fileB), "file in the directory that the link names")
				for _, dir := range []string{filepath.Dir(parkedA), filepath.Dir(fileB)} {
					entries, err := os.ReadDir(dir)
					require.NoError(t, err)
					assert.Lenf(t, entries, 1, "leftover files in %s", dir)
				}
			})
		}
	}
}

// TestInstall_ProjectConcurrentSwap replaces a directory on the install
// path with a link while an install runs. The delay before the swap
// varies from zero to a little more than the duration of an install. The
// test measures that duration again and again, because it changes with
// the load on the machine, and it counts only swaps that began and ended
// while the install was running. A busy machine can keep that count low,
// which says nothing about the install, so the test then ends as skipped.
func TestInstall_ProjectConcurrentSwap(t *testing.T) {
	if min(runtime.NumCPU(), runtime.GOMAXPROCS(0)) < 2 {
		t.Skip("a swap overlaps a running install only with two or more CPUs")
	}
	const (
		overlaps    = 150  // swaps that should land inside a running install
		maxInstalls = 3000 // stop here if fewer do
		batch       = 25   // installs between two measurements
		rulesA      = "# Rules A\n"
		rulesB      = "# Rules B\n"
	)
	claude, err := NewClaudeRenderer().Render(testSkill())
	require.NoError(t, err)
	agents := []struct {
		renderer Renderer
		link     map[string]string
		swapped  string // directory that the swap replaces
		file     string // install target below that directory
		want     func(existing string) string
	}{
		{
			renderer: NewClaudeRenderer(),
			link:     map[string]string{".claude": ".agents"},
			swapped:  ".agents",
			file:     "skills/demo/SKILL.md",
			want:     func(string) string { return string(claude) },
		},
		{
			renderer: NewCodexRenderer(),
			link:     map[string]string{"AGENTS.md": "docs/instructions.md"},
			swapped:  "docs",
			file:     "instructions.md",
			want:     func(existing string) string { return existing + "\n" + renderSection(testSkill()) },
		},
	}
	for _, agent := range agents {
		for _, linkTo := range []string{"../outside/linked-dir", "team"} {
			t.Run(agent.renderer.AgentName()+" to "+linkTo, func(t *testing.T) {
				project, outside := newProject(t)
				fileA := filepath.Join(agent.swapped, agent.file)
				fileB := filepath.Join("team", agent.file)
				layout{files: map[string]string{fileA: rulesA, fileB: rulesB}, links: agent.link}.create(t, project, outside)
				external := filepath.Join(outside, "linked-dir", agent.file)
				require.NoError(t, os.MkdirAll(filepath.Dir(external), 0o750))
				require.NoError(t, os.WriteFile(external, []byte(externalText), 0o600))
				beforeOutside := snapshotTree(t, outside)
				parked := agent.swapped + ".parked"
				parkedA := filepath.Join(parked, agent.file)
				opts := nonInteractive()
				opts.Force = true

				install := func() (path string, began, ended time.Time, err error) {
					began = time.Now()
					path, err = Install(agent.renderer, testSkill(), opts)
					return path, began, time.Now(), err
				}
				// measure returns the median duration of installs without a swap.
				measure := func() time.Duration {
					var durations []time.Duration
					for range 5 {
						_, began, ended, err := install()
						require.NoError(t, err)
						durations = append(durations, ended.Sub(began))
						require.NoError(t, os.WriteFile(fileA, []byte(rulesA), 0o600))
					}
					slices.Sort(durations)
					return durations[len(durations)/2]
				}

				var installTime time.Duration
				var overlapped, installed, refused int
				for n := 0; overlapped < overlaps && n < maxInstalls; n++ {
					if n%batch == 0 {
						installTime = measure()
					}
					// 37 and 100 have no common factor, so every 100 installs use
					// each delay from 0% to 124% of the install time once.
					delay := installTime * time.Duration(n*37%100) / 80
					ready := make(chan struct{})
					var swapBegan, swapEnded time.Time
					var recreated bool
					swapErr := make(chan error, 1)
					go func() {
						close(ready)
						for began := time.Now(); time.Since(began) < delay; {
							runtime.Gosched()
						}
						swapBegan = time.Now()
						err := os.Rename(agent.swapped, parked)
						if err == nil {
							// The install can recreate the directory before the link exists.
							if err = os.Symlink(linkTo, agent.swapped); os.IsExist(err) {
								recreated, err = true, nil
							}
						}
						swapEnded = time.Now()
						swapErr <- err
					}()
					<-ready
					path, began, ended, err := install()
					require.NoError(t, <-swapErr)
					if swapBegan.After(began) && swapEnded.Before(ended) {
						overlapped++
					}

					wantA, wantB := rulesA, rulesB
					switch {
					case err != nil:
						refused++
					case path == fileB:
						installed++
						wantB = agent.want(rulesB)
					default:
						installed++
						require.Equal(t, fileA, path)
						if !recreated {
							wantA = agent.want(rulesA)
						}
					}
					require.Equalf(t, wantA, readFile(t, parkedA), "file A after install of %q, err %v", path, err)
					require.Equalf(t, wantB, readFile(t, fileB), "file B after install of %q, err %v", path, err)
					for _, dir := range []string{filepath.Dir(parkedA), filepath.Dir(fileB)} {
						entries, err := os.ReadDir(dir)
						require.NoError(t, err)
						require.Lenf(t, entries, 1, "leftover files in %s", dir)
					}

					require.NoError(t, os.RemoveAll(agent.swapped))
					require.NoError(t, os.Rename(parked, agent.swapped))
					require.NoError(t, os.WriteFile(fileA, []byte(rulesA), 0o600))
					require.NoError(t, os.WriteFile(fileB, []byte(rulesB), 0o600))
				}

				t.Logf("installed %d, refused %d, last install time %v", installed, refused, installTime)
				assert.Equal(t, beforeOutside, snapshotTree(t, outside), "tree outside the project changed")
				assertNoRegularFileContains(t, project, externalText)
				if overlapped < overlaps {
					t.Skipf("only %d of %d swaps landed inside a running install", overlapped, overlaps)
				}
			})
		}
	}
}

// TestInstall_ProjectRefusesFileOfAnotherInstall installs the skill that
// the command ships. --force does not lift the refusal.
func TestInstall_ProjectRefusesFileOfAnotherInstall(t *testing.T) {
	const (
		claudeFile = ".claude/skills/using-holodeck/SKILL.md"
		cursorFile = ".cursor/rules/using-holodeck.mdc"
		mayUse     = ", which another agent, skill or rule may use; remove the link or point it at a file "
		claudeFix  = mayUse + "whose path ends in using-holodeck/SKILL.md, then rerun"
		cursorFix  = mayUse + "whose path ends in using-holodeck.mdc, then rerun"
		sectionFix = mayUse + "that is not a SKILL.md or .mdc file, then rerun"
	)
	catalog, err := Catalog()
	require.NoError(t, err)
	i := slices.IndexFunc(catalog, func(s Skill) bool { return s.Name == "using-holodeck" })
	require.GreaterOrEqual(t, i, 0, "using-holodeck is not in the catalog")
	shipped := catalog[i]
	tests := []struct {
		name     string
		renderer Renderer
		file     string            // existing file that must keep its content
		links    map[string]string // install path to link target
		wantErr  string
	}{
		{
			name:     "cursor file links to another rule",
			renderer: NewCursorRenderer(),
			file:     ".cursor/rules/team.mdc",
			links:    map[string]string{cursorFile: "team.mdc"},
			wantErr:  cursorFile + " resolves to .cursor/rules/team.mdc" + cursorFix,
		},
		{
			name:     "cursor file links to a rule with a longer name",
			renderer: NewCursorRenderer(),
			file:     ".cursor/rules/not-using-holodeck.mdc",
			links:    map[string]string{cursorFile: "not-using-holodeck.mdc"},
			wantErr:  cursorFile + " resolves to .cursor/rules/not-using-holodeck.mdc" + cursorFix,
		},
		{
			name:     "cursor file links to CLAUDE.md",
			renderer: NewCursorRenderer(),
			file:     "CLAUDE.md",
			links:    map[string]string{cursorFile: "../../CLAUDE.md"},
			wantErr:  cursorFile + " resolves to CLAUDE.md" + cursorFix,
		},
		{
			name:     "cursor file links to the claude file",
			renderer: NewCursorRenderer(),
			file:     claudeFile,
			links:    map[string]string{cursorFile: "../../" + claudeFile},
			wantErr:  cursorFile + " resolves to " + claudeFile + cursorFix,
		},
		{
			name:     "claude directory links to another skill",
			renderer: NewClaudeRenderer(),
			file:     ".claude/skills/my-skill/SKILL.md",
			links:    map[string]string{".claude/skills/using-holodeck": "my-skill"},
			wantErr:  claudeFile + " resolves to .claude/skills/my-skill/SKILL.md" + claudeFix,
		},
		{
			name:     "claude file links to its name in lower case",
			renderer: NewClaudeRenderer(),
			file:     "shared/using-holodeck/skill.md",
			links:    map[string]string{claudeFile: "../../../shared/using-holodeck/skill.md"},
			wantErr:  claudeFile + " resolves to shared/using-holodeck/skill.md" + claudeFix,
		},
		{
			name:     "claude file links to the cursor file",
			renderer: NewClaudeRenderer(),
			file:     cursorFile,
			links:    map[string]string{claudeFile: "../../../" + cursorFile},
			wantErr:  claudeFile + " resolves to " + cursorFile + claudeFix,
		},
		{
			name:     "claude file links to the codex file",
			renderer: NewClaudeRenderer(),
			file:     "AGENTS.md",
			links:    map[string]string{claudeFile: "../../../AGENTS.md"},
			wantErr:  claudeFile + " resolves to AGENTS.md" + claudeFix,
		},
		{
			name:     "claude and cursor link to one file, cursor with an absolute link",
			renderer: NewClaudeRenderer(),
			file:     "shared/x.md",
			links:    map[string]string{claudeFile: "../../../shared/x.md", cursorFile: "{project}/shared/x.md"},
			wantErr:  claudeFile + " resolves to shared/x.md" + claudeFix,
		},
		{
			name:     "claude and cursor link to one file, cursor through the parent of the project",
			renderer: NewClaudeRenderer(),
			file:     "shared/x.md",
			links:    map[string]string{claudeFile: "../../../shared/x.md", cursorFile: "../../../project/shared/x.md"},
			wantErr:  claudeFile + " resolves to shared/x.md" + claudeFix,
		},
		{
			name:     "codex file links to another skill",
			renderer: NewCodexRenderer(),
			file:     ".claude/skills/my-skill/SKILL.md",
			links:    map[string]string{"AGENTS.md": ".claude/skills/my-skill/SKILL.md"},
			wantErr:  "AGENTS.md resolves to .claude/skills/my-skill/SKILL.md" + sectionFix,
		},
		{
			name:     "codex file links to a skill spelled in lower case",
			renderer: NewCodexRenderer(),
			file:     ".claude/skills/my-skill/skill.md",
			links:    map[string]string{"AGENTS.md": ".claude/skills/my-skill/skill.md"},
			wantErr:  "AGENTS.md resolves to .claude/skills/my-skill/skill.md" + sectionFix,
		},
		{
			name:     "gemini file links to a rule spelled in upper case",
			renderer: NewGeminiRenderer(),
			file:     ".cursor/rules/TEAM.MDC",
			links:    map[string]string{"GEMINI.md": ".cursor/rules/TEAM.MDC"},
			wantErr:  "GEMINI.md resolves to .cursor/rules/TEAM.MDC" + sectionFix,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			project, outside := newProject(t)
			layout{files: map[string]string{tc.file: "# Team text\n"}, links: tc.links}.create(t, project, outside)
			before := snapshotTree(t, project)

			opts := nonInteractive()
			opts.Force = true
			_, err := Install(tc.renderer, shipped, opts)

			assert.EqualError(t, err, tc.wantErr)
			assert.Equal(t, before, snapshotTree(t, project), "project tree changed")
		})
	}
}

// TestInstall_ProjectOwnFileWithLinkFromAnotherAgent verifies that an
// agent can still install to its own path when another agent links to it.
func TestInstall_ProjectOwnFileWithLinkFromAnotherAgent(t *testing.T) {
	project, outside := newProject(t)
	claudeFile := ".claude/skills/demo/SKILL.md"
	layout{
		files: map[string]string{claudeFile: "old\n"},
		links: map[string]string{".cursor/rules/demo.mdc": "../../" + claudeFile},
	}.create(t, project, outside)

	opts := nonInteractive()
	opts.Force = true
	path, err := Install(NewClaudeRenderer(), testSkill(), opts)

	require.NoError(t, err)
	assert.Equal(t, claudeFile, path)
	want, err := NewClaudeRenderer().Render(testSkill())
	require.NoError(t, err)
	assert.Equal(t, string(want), readFile(t, claudeFile))
}

func TestInstall_KeepsPermissionBits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	skillFile := ".claude/skills/demo/SKILL.md"
	tests := []struct {
		name     string
		renderer Renderer
		global   bool
		file     string // existing file; empty for a new install
		links    map[string]string
		mode     fs.FileMode
		written  string
	}{
		{name: "codex file", renderer: NewCodexRenderer(), file: "AGENTS.md", mode: 0o644, written: "AGENTS.md"},
		{
			name:     "codex file through a link",
			renderer: NewCodexRenderer(),
			file:     "CLAUDE.md",
			links:    map[string]string{"AGENTS.md": "CLAUDE.md"},
			mode:     0o664,
			written:  "CLAUDE.md",
		},
		{name: "claude file", renderer: NewClaudeRenderer(), file: skillFile, mode: 0o640, written: skillFile},
		{
			name:     "claude file through a link",
			renderer: NewClaudeRenderer(),
			file:     "shared/demo/SKILL.md",
			links:    map[string]string{skillFile: "../../../shared/demo/SKILL.md"},
			mode:     0o444,
			written:  "shared/demo/SKILL.md",
		},
		{
			name:     "global codex file",
			renderer: NewCodexRenderer(),
			global:   true,
			file:     filepath.Join(home, ".codex", "AGENTS.md"),
			mode:     0o644,
			written:  filepath.Join(home, ".codex", "AGENTS.md"),
		},
		{name: "new codex file", renderer: NewCodexRenderer(), mode: 0o600, written: "AGENTS.md"},
		{name: "new claude file", renderer: NewClaudeRenderer(), mode: 0o600, written: skillFile},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			project, outside := newProject(t)
			if tc.file != "" {
				layout{files: map[string]string{tc.file: "# Rules\n"}, links: tc.links}.create(t, project, outside)
				require.NoError(t, os.Chmod(tc.file, tc.mode))
			}

			opts := nonInteractive()
			opts.Force = true
			opts.Global = tc.global
			path, err := Install(tc.renderer, testSkill(), opts)

			require.NoError(t, err)
			assert.Equal(t, tc.written, path)
			assert.Contains(t, readFile(t, tc.written), "Demo body.")
			info, err := os.Lstat(tc.written)
			require.NoError(t, err)
			assert.Equal(t, tc.mode, info.Mode())
		})
	}
}

func TestInstall_MarkerLines(t *testing.T) {
	section := renderSection(testSkill())
	begin, end := "<!-- BEGIN holodeck-skill:demo -->", "<!-- END holodeck-skill:demo -->"
	quoted := "Never edit between `" + begin + "` and `" + end + "` by hand.\n"
	spaceBlock := "    " + begin + "\n    our notes on the block\n    " + end + "\n"
	tabBlock := "\t" + begin + "\n\tour notes on the block\n\t" + end + "\n"
	tests := []struct {
		name    string
		initial string
		want    string
	}{
		{name: "line quotes both markers", initial: "# Rules\n\n" + quoted, want: "# Rules\n\n" + quoted + "\n" + section},
		{name: "section then a line that quotes END", initial: section + "\nStop at " + end + ".\n", want: section + "\nStop at " + end + ".\n"},
		{name: "line quotes BEGIN before the section", initial: "See " + begin + "\n\n" + section, want: "See " + begin + "\n\n" + section},
		{
			name:    "byte order mark before the section",
			initial: "\ufeff" + begin + "\nold body\n" + end + "\nTail.\n",
			want:    "\ufeff" + section + "Tail.\n",
		},
		{
			name:    "blanks after both markers",
			initial: "# Rules  \n\n" + begin + "  \nold body\n" + end + "\t\n  Tail.  \n",
			want:    "# Rules  \n\n" + section + "  Tail.  \n",
		},
		{
			name:    "blank after BEGIN only",
			initial: begin + " \nold body\n" + end + "\nTail.\n",
			want:    section + "Tail.\n",
		},
		{
			name:    "indented markers",
			initial: "- Rules\n\n  " + begin + "\n  old body\n   " + end + "\n  Tail.\n",
			want:    "- Rules\n\n  " + section + "  Tail.\n",
		},
		{
			name:    "code block indented with 4 spaces quotes the markers",
			initial: "# Rules\n\n" + spaceBlock + "\nKeep.\n",
			want:    "# Rules\n\n" + spaceBlock + "\nKeep.\n\n" + section,
		},
		{
			name:    "code block indented with a tab quotes the markers",
			initial: "# Rules\n\n" + tabBlock + "\nKeep.\n",
			want:    "# Rules\n\n" + tabBlock + "\nKeep.\n\n" + section,
		},
		{
			name:    "code block quotes the markers before a section",
			initial: "# Rules\n\n" + spaceBlock + "\n" + begin + "\nold body\n" + end + "\nTail.\n",
			want:    "# Rules\n\n" + spaceBlock + "\n" + section + "Tail.\n",
		},
		{
			name:    "section with CRLF line ends",
			initial: "# Rules\r\n\r\n" + begin + "\r\nold body\r\n" + end + "\r\nTail.\r\n",
			want:    "# Rules\r\n\r\n" + section + "Tail.\r\n",
		},
		{
			name:    "section with a line that starts with a marker of another skill",
			initial: begin + "\n<!-- BEGIN holodeck-skill:other --> starts the other section.\n" + end + "\nTail.\n",
			want:    section + "Tail.\n",
		},
		{name: "END without a line end", initial: "# Rules\n" + begin + "\nold body\n" + end, want: "# Rules\n" + section},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newProject(t)
			require.NoError(t, os.WriteFile("AGENTS.md", []byte(tc.initial), 0o600))

			for attempt := 1; attempt <= 2; attempt++ {
				_, err := Install(NewCodexRenderer(), testSkill(), nonInteractive())
				require.NoErrorf(t, err, "install attempt %d", attempt)
				assert.Equalf(t, tc.want, readFile(t, "AGENTS.md"), "install attempt %d", attempt)
			}
		})
	}
}

func TestInstall_ProjectRejectsNonRegularInstallFile(t *testing.T) {
	for _, r := range []Renderer{NewCodexRenderer(), NewClaudeRenderer()} {
		t.Run(r.AgentName(), func(t *testing.T) {
			project, _ := newProject(t)
			dest, err := r.InstallPath(testSkill(), false)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(dest, 0o750))
			before := snapshotTree(t, project)

			opts := nonInteractive()
			opts.Force = true
			_, err = Install(r, testSkill(), opts)

			assert.EqualError(t, err, dest+" is not a regular file; move it aside, then rerun")
			assert.Equal(t, before, snapshotTree(t, project), "project tree changed")
		})
	}
}

// pathRenderer reports a fixed install path so tests can exercise paths
// that the built-in renderers never return.
type pathRenderer struct {
	path   string
	single bool
}

func (pathRenderer) AgentName() string { return "test" }

func (p pathRenderer) Render(s Skill) ([]byte, error) {
	if p.single {
		return []byte(renderSection(s)), nil
	}
	return []byte("rendered\n"), nil
}

func (p pathRenderer) InstallPath(Skill, bool) (string, error) { return p.path, nil }

func (p pathRenderer) SingleFile() bool { return p.single }

func TestInstall_ProjectRejectsEscapingPath(t *testing.T) {
	tests := []struct {
		name   string
		path   func(outside string) string
		single bool
	}{
		{
			name:   "single-file parent traversal",
			path:   func(string) string { return filepath.Join("..", "outside", "instructions.md") },
			single: true,
		},
		{
			name: "per-file parent traversal",
			path: func(string) string { return filepath.Join("..", "outside", "new.md") },
		},
		{
			name: "per-file absolute path",
			path: func(outside string) string { return filepath.Join(outside, "absolute.md") },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			project, outside := newProject(t)
			dest := tc.path(outside)
			beforeProject := snapshotTree(t, project)
			beforeOutside := snapshotTree(t, outside)

			opts := nonInteractive()
			opts.Force = true
			_, err := Install(pathRenderer{path: dest, single: tc.single}, testSkill(), opts)

			assert.EqualError(t, err, "install path "+dest+" is outside the project directory")
			assert.Equal(t, beforeProject, snapshotTree(t, project), "project tree changed")
			assert.Equal(t, beforeOutside, snapshotTree(t, outside), "tree outside the project changed")
		})
	}
}

func TestInstall_RejectsMalformedMarkers(t *testing.T) {
	const policy = "Keep this policy text.\n"
	begin := "<!-- BEGIN holodeck-skill:demo -->\n"
	end := "<!-- END holodeck-skill:demo -->\n"
	const fix = "; edit the file so skill demo has one BEGIN marker followed by one END marker," +
		" or remove the stray markers, then rerun"
	tests := []struct {
		name    string
		content string
		problem string
	}{
		{
			name:    "unmatched begin",
			content: "# Policy\n\n" + begin + policy,
			problem: "found 1 BEGIN and 0 END markers for skill demo",
		},
		{
			name:    "unmatched end",
			content: "# Policy\n\n" + policy + end + "Tail text.\n",
			problem: "found 0 BEGIN and 1 END markers for skill demo",
		},
		{
			name:    "duplicate section",
			content: begin + "old\n" + end + policy + begin + "old\n" + end,
			problem: "found 2 BEGIN and 2 END markers for skill demo",
		},
		{
			name:    "reversed markers",
			content: end + policy + begin,
			problem: "the END marker for skill demo precedes its BEGIN marker",
		},
		{
			name: "section encloses another skill marker",
			content: begin + "<!-- BEGIN holodeck-skill:other -->\n" + end +
				policy + "<!-- END holodeck-skill:other -->\n",
			problem: "the section for skill demo contains a marker of another skill",
		},
	}
	for _, r := range []Renderer{NewCodexRenderer(), NewGeminiRenderer()} {
		for _, tc := range tests {
			t.Run(r.AgentName()+"/"+tc.name, func(t *testing.T) {
				project, _ := newProject(t)
				dest, err := r.InstallPath(testSkill(), false)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(dest, []byte(tc.content), 0o644)) // #nosec G306 -- usual mode of a shared project file
				before := snapshotTree(t, project)

				for attempt := 1; attempt <= 2; attempt++ {
					_, err := Install(r, testSkill(), nonInteractive())
					assert.EqualErrorf(t, err, dest+": "+tc.problem+fix, "install attempt %d", attempt)
				}

				assert.Contains(t, readFile(t, dest), policy)
				assert.Equal(t, before, snapshotTree(t, project), "project tree changed")
			})
		}
	}
}

func TestInstall_SingleFileReinstallPreservesUserText(t *testing.T) {
	s := testSkill()
	other := "<!-- BEGIN holodeck-skill:other -->\nOther body.\n<!-- END holodeck-skill:other -->\n"
	for _, r := range []Renderer{NewCodexRenderer(), NewGeminiRenderer()} {
		rendered, err := r.Render(s)
		require.NoError(t, err)
		section := string(rendered)
		tests := []struct {
			name    string
			missing bool
			initial string
			want    string
		}{
			{name: "creates missing file", missing: true, want: section},
			{
				name:    "appends after user text",
				initial: "# Team rules\n\nRun gofmt before commit.\n",
				want:    "# Team rules\n\nRun gofmt before commit.\n\n" + section,
			},
			{
				name:    "appends after text without trailing newline",
				initial: "# Team rules",
				want:    "# Team rules\n\n" + section,
			},
			{
				name: "replaces existing section in place",
				initial: "# Top\n\n<!-- BEGIN holodeck-skill:demo -->\nold body\n" +
					"<!-- END holodeck-skill:demo -->\n# Bottom\n",
				want: "# Top\n\n" + section + "# Bottom\n",
			},
			{
				name:    "keeps another skill section",
				initial: other,
				want:    other + "\n" + section,
			},
		}
		for _, tc := range tests {
			t.Run(r.AgentName()+"/"+tc.name, func(t *testing.T) {
				newProject(t)
				dest, err := r.InstallPath(s, false)
				require.NoError(t, err)
				if !tc.missing {
					require.NoError(t, os.WriteFile(dest, []byte(tc.initial), 0o600))
				}

				_, err = Install(r, s, nonInteractive())
				require.NoError(t, err)
				first := readFile(t, dest)
				_, err = Install(r, s, nonInteractive())
				require.NoError(t, err)
				second := readFile(t, dest)

				assert.Equal(t, tc.want, first)
				assert.Equal(t, first, second, "second install changed the file")
			})
		}
	}
}

func TestInstall_ProjectNormalInstall(t *testing.T) {
	tests := []struct {
		renderer Renderer
		want     string
	}{
		{renderer: NewClaudeRenderer(), want: filepath.Join(".claude", "skills", "demo", "SKILL.md")},
		{renderer: NewCursorRenderer(), want: filepath.Join(".cursor", "rules", "demo.mdc")},
		{renderer: NewCodexRenderer(), want: "AGENTS.md"},
		{renderer: NewGeminiRenderer(), want: "GEMINI.md"},
	}
	for _, tc := range tests {
		for _, existingDir := range []bool{false, true} {
			name := tc.renderer.AgentName() + "/empty project"
			if existingDir {
				name = tc.renderer.AgentName() + "/existing parent directory"
			}
			t.Run(name, func(t *testing.T) {
				project, outside := newProject(t)
				if existingDir {
					require.NoError(t, os.MkdirAll(filepath.Dir(tc.want), 0o750))
				}
				beforeOutside := snapshotTree(t, outside)

				path, err := Install(tc.renderer, testSkill(), nonInteractive())
				require.NoError(t, err)

				assert.Equal(t, tc.want, path)
				info, err := os.Lstat(filepath.Join(project, tc.want))
				require.NoError(t, err)
				assert.True(t, info.Mode().IsRegular(), "mode = %v, want regular file", info.Mode())
				want, err := tc.renderer.Render(testSkill())
				require.NoError(t, err)
				assert.Equal(t, string(want), readFile(t, filepath.Join(project, tc.want)))
				entries, err := os.ReadDir(filepath.Join(project, filepath.Dir(tc.want)))
				require.NoError(t, err)
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				assert.Equal(t, []string{filepath.Base(tc.want)}, names, "unexpected files next to the install")
				assert.Equal(t, beforeOutside, snapshotTree(t, outside), "tree outside the project changed")
			})
		}
	}
}

func TestInstall_ProjectPerFileOverwrite(t *testing.T) {
	dest := filepath.Join(".claude", "skills", "demo", "SKILL.md")
	t.Run("existing file without force", func(t *testing.T) {
		project, _ := newProject(t)
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o750))
		require.NoError(t, os.WriteFile(dest, []byte("old\n"), 0o644)) // #nosec G306 -- usual mode of a shared project file
		before := snapshotTree(t, project)

		_, err := Install(NewClaudeRenderer(), testSkill(), nonInteractive())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "--force")
		assert.Equal(t, before, snapshotTree(t, project))
	})
	t.Run("existing file with force", func(t *testing.T) {
		newProject(t)
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o750))
		require.NoError(t, os.WriteFile(dest, []byte("old\n"), 0o600))

		opts := nonInteractive()
		opts.Force = true
		_, err := Install(NewClaudeRenderer(), testSkill(), opts)

		require.NoError(t, err)
		want, err := NewClaudeRenderer().Render(testSkill())
		require.NoError(t, err)
		assert.Equal(t, string(want), readFile(t, dest))
	})
}

func TestInstall_GlobalFollowsLinksInHome(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	dotfiles := filepath.Join(base, "dotfiles", "claude")
	require.NoError(t, os.MkdirAll(home, 0o750))
	require.NoError(t, os.MkdirAll(dotfiles, 0o750))
	require.NoError(t, os.Symlink(dotfiles, filepath.Join(home, ".claude")))
	t.Setenv("HOME", home)

	opts := nonInteractive()
	opts.Global = true
	path, err := Install(NewClaudeRenderer(), testSkill(), opts)

	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".claude", "skills", "demo", "SKILL.md"), path)
	want, err := NewClaudeRenderer().Render(testSkill())
	require.NoError(t, err)
	assert.Equal(t, string(want), readFile(t, filepath.Join(dotfiles, "skills", "demo", "SKILL.md")))
}

func TestInstall_GlobalRejectsMalformedMarkers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dest := filepath.Join(home, ".codex", "AGENTS.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o750))
	content := "# Policy\n\n<!-- BEGIN holodeck-skill:demo -->\nKeep this policy text.\n"
	require.NoError(t, os.WriteFile(dest, []byte(content), 0o644)) // #nosec G306 -- usual mode of a shared project file
	before := snapshotTree(t, home)

	opts := nonInteractive()
	opts.Global = true
	_, err := Install(NewCodexRenderer(), testSkill(), opts)

	assert.EqualError(t, err, dest+": found 1 BEGIN and 0 END markers for skill demo; edit the file so"+
		" skill demo has one BEGIN marker followed by one END marker, or remove the stray markers, then rerun")
	assert.Equal(t, before, snapshotTree(t, home), "home tree changed")
}
