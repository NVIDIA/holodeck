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
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NVIDIA/holodeck/internal/logger"

	cli "github.com/urfave/cli/v3"
)

// newAddCommand builds a *cli.Command whose positional Args() are the given
// args. urfave/cli v3 has no exported constructor for a parsed Command, so we
// run a throwaway root and capture the sub-command from its Action. The
// command's flag fields are populated by the caller directly on the command
// struct before invocation, so this helper only needs to carry the positionals.
func newAddCommand(t *testing.T, args []string) *cli.Command {
	t.Helper()
	var captured *cli.Command
	root := &cli.Command{
		Name: "holodeck",
		Commands: []*cli.Command{
			{
				Name: "add",
				Action: func(_ context.Context, cmd *cli.Command) error {
					captured = cmd
					return nil
				},
			},
		},
	}
	if err := root.Run(context.Background(), append([]string{"holodeck", "add"}, args...)); err != nil {
		t.Fatalf("building test command with args %v: %v", args, err)
	}
	return captured
}

func TestRunAdd_NoAgentFlag(t *testing.T) {
	var buf bytes.Buffer
	c := &command{log: logger.NewLogger(), out: &buf, skillName: "using-holodeck"}
	err := c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"}))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "at least one of --claude") {
		t.Errorf("error = %v, want it to mention agent flags", err)
	}
}

func TestRunAdd_NoNameNoAll(t *testing.T) {
	var buf bytes.Buffer
	c := &command{log: logger.NewLogger(), out: &buf, claude: true}
	err := c.runAdd(context.Background(), newAddCommand(t, nil))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "skill name required") {
		t.Errorf("error = %v, want it to mention required name", err)
	}
}

func TestRunAdd_NameAndAll(t *testing.T) {
	var buf bytes.Buffer
	c := &command{log: logger.NewLogger(), out: &buf, claude: true, all: true}
	err := c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"}))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "mutually exclusive") {
		t.Errorf("error = %v, want mutual-exclusivity message", err)
	}
}

func TestRunAdd_UnknownSkill(t *testing.T) {
	var buf bytes.Buffer
	c := &command{log: logger.NewLogger(), out: &buf, claude: true}
	err := c.runAdd(context.Background(), newAddCommand(t, []string{"no-such-skill"}))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error = %v, want not-found message", err)
	}
}

func TestRunAdd_StdoutMultiTarget(t *testing.T) {
	var buf bytes.Buffer
	c := &command{
		log: logger.NewLogger(), out: &buf,
		claude: true, cursor: true,
		stdout: true,
	}
	err := c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"}))
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "--stdout requires") {
		t.Errorf("error = %v, want stdout-restriction message", err)
	}
}

func TestRunAdd_DryRun_ClaudeOnly(t *testing.T) {
	// Use --dry-run so no files are written, but the run path
	// exercises full resolution + per-renderer iteration.
	tmp := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir: %v", err)
	}

	var buf bytes.Buffer
	c := &command{
		log: logger.NewLogger(), out: &buf,
		claude: true, dryRun: true,
	}
	if err := c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"})); err != nil {
		t.Fatalf("runAdd: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "would write") {
		t.Errorf("dry-run output missing 'would write'; got:\n%s", out)
	}
	if !strings.Contains(out, filepath.Join(".claude", "skills", "using-holodeck", "SKILL.md")) {
		t.Errorf("dry-run output missing expected path; got:\n%s", out)
	}
}

func TestRunAdd_AllAgents_SetsAllFour(t *testing.T) {
	tmp := t.TempDir()
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	if err := os.Chdir(tmp); err != nil {
		t.Fatalf("Chdir: %v", err)
	}

	var buf bytes.Buffer
	c := &command{
		log: logger.NewLogger(), out: &buf,
		allAgents: true, dryRun: true,
	}
	if err := c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"})); err != nil {
		t.Fatalf("runAdd: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"SKILL.md", ".mdc", "AGENTS.md", "GEMINI.md"} {
		if !strings.Contains(out, want) {
			t.Errorf("expected --all-agents to render for %s; got:\n%s", want, out)
		}
	}
}

// TestRunAdd_ReportsWrittenFile verifies that the command names the file it
// wrote when a project link redirects the install, and that two agents whose
// files link to the same target end with one section in it.
func TestRunAdd_ReportsWrittenFile(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("CLAUDE.md", []byte("# Shared rules\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	for _, link := range []string{"AGENTS.md", "GEMINI.md"} {
		if err := os.Symlink("CLAUDE.md", link); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
	}

	var buf bytes.Buffer
	c := &command{log: logger.NewLogger(), out: &buf, codex: true, gemini: true}
	if err := c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"})); err != nil {
		t.Fatalf("runAdd: %v", err)
	}
	c = &command{log: logger.NewLogger(), out: &buf, cursor: true}
	if err := c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"})); err != nil {
		t.Fatalf("runAdd: %v", err)
	}

	want := "installed using-holodeck for codex -> AGENTS.md (written to CLAUDE.md)\n" +
		"installed using-holodeck for gemini -> GEMINI.md (written to CLAUDE.md)\n" +
		"installed using-holodeck for cursor -> .cursor/rules/using-holodeck.mdc\n"
	if got := buf.String(); got != want {
		t.Errorf("output =\n%s\nwant\n%s", got, want)
	}
	data, err := os.ReadFile("CLAUDE.md")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if n := strings.Count(string(data), "<!-- BEGIN holodeck-skill:using-holodeck -->"); n != 1 {
		t.Errorf("CLAUDE.md holds %d sections, want 1", n)
	}
}

// TestRunAdd_KeepsFileOfOtherAgent verifies that --force does not replace the
// Claude file with the Cursor one when the Cursor path links to it.
func TestRunAdd_KeepsFileOfOtherAgent(t *testing.T) {
	const claudeFile = ".claude/skills/using-holodeck/SKILL.md"
	tests := []struct {
		name string
		cmd  command
		want string // output before the error
	}{
		{name: "cursor", cmd: command{cursor: true}},
		{
			name: "claude and cursor",
			cmd:  command{claude: true, cursor: true},
			want: "installed using-holodeck for claude -> " + claudeFile + "\n",
		},
		{
			name: "all agents",
			cmd:  command{allAgents: true},
			want: "installed using-holodeck for claude -> " + claudeFile + "\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			var buf bytes.Buffer
			first := &command{log: logger.NewLogger(), out: &buf, claude: true}
			if err := first.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"})); err != nil {
				t.Fatalf("runAdd: %v", err)
			}
			before, err := os.ReadFile(claudeFile)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if err := os.MkdirAll(".cursor/rules", 0o750); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.Symlink("../../"+claudeFile, ".cursor/rules/using-holodeck.mdc"); err != nil {
				t.Fatalf("Symlink: %v", err)
			}

			buf.Reset()
			c := tc.cmd
			c.log, c.out, c.force = logger.NewLogger(), &buf, true
			err = c.runAdd(context.Background(), newAddCommand(t, []string{"using-holodeck"}))

			wantErr := ".cursor/rules/using-holodeck.mdc resolves to " + claudeFile + ", which another agent, skill or rule" +
				" may use; remove the link or point it at a file whose path ends in using-holodeck.mdc, then rerun"
			if err == nil || err.Error() != wantErr {
				t.Errorf("error = %v\nwant %s", err, wantErr)
			}
			if got := buf.String(); got != tc.want {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
			after, err := os.ReadFile(claudeFile)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("%s changed:\n%s", claudeFile, after)
			}
		})
	}
}

// TestBuildAddCommand_DescriptionUsesNaturalOrderExamples verifies the
// in-binary --help shows natural (positional-first) ordering now that v3
// parses interspersed flags (#813). Guards against reverting the examples to
// the flag-first ordering the #812 workaround required. Reverting the example
// in add.go to "skill add --claude using-holodeck" turns this RED.
func TestBuildAddCommand_DescriptionUsesNaturalOrderExamples(t *testing.T) {
	c := &command{log: logger.NewLogger()}
	desc := c.buildAddCommand().Description
	if !strings.Contains(desc, "skill add using-holodeck --claude") {
		t.Errorf("Description missing natural-order example %q; got:\n%s",
			"skill add using-holodeck --claude", desc)
	}
}

// TestNewCommand_HasAddSubcommand verifies that NewCommand wires
// the `add` subcommand into the skill command. Catches: add subcommand
// dropped from build() or renamed.
func TestNewCommand_HasAddSubcommand(t *testing.T) {
	cmd := NewCommand(logger.NewLogger())
	if cmd == nil {
		t.Fatal("NewCommand returned nil")
	}
	var hasAdd bool
	for _, sub := range cmd.Commands {
		if sub.Name == "add" {
			hasAdd = true
			break
		}
	}
	if !hasAdd {
		t.Errorf("missing 'add' subcommand in skill command")
	}
}
