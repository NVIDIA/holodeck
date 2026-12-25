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
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/mattn/go-isatty"
)

const (
	sectionBeginPrefix = "<!-- BEGIN holodeck-skill:"
	sectionEndPrefix   = "<!-- END holodeck-skill:"
	sectionSuffix      = " -->"

	// maxProjectLinks bounds link resolution so that a loop ends in an
	// error. Linux uses the same limit.
	maxProjectLinks = 40

	// maxMarkerIndent is the number of spaces that may precede a section
	// marker. CommonMark reads a line with more as part of a code block.
	maxMarkerIndent = 3
)

// InstallOptions controls how a skill is written to disk.
type InstallOptions struct {
	Global bool
	Force  bool
	DryRun bool
	Stdin  io.Reader   // for overwrite prompt; defaults to os.Stdin
	Stdout io.Writer   // for prompts and dry-run output; defaults to os.Stdout
	Stderr io.Writer   // for warnings; defaults to os.Stderr
	IsTTY  func() bool // override TTY check; defaults to isatty on Stdin
}

// Install renders the skill via r and writes it to the renderer's
// install path. Returns the path written to, which differs from the
// install path when a project link redirects it.
//
// For per-file renderers (Claude, Cursor), the rendered bytes become
// the entire file. If the destination exists and Force is false:
//   - TTY → prompt y/N
//   - Non-TTY → error out with a message mentioning --force
//
// For single-file renderers (Codex, Gemini), the rendered bytes are
// a section block, and the existing file's other content is preserved.
// Re-installing the same skill is idempotent. A file whose section
// markers for the skill are unmatched, repeated, reversed or enclose
// another skill's marker is left unchanged and reported as an error.
//
// A replaced file keeps its permission bits. A new file gets mode 0600.
//
// Project installs (Global false) stay inside the working directory.
// They follow relative symbolic links to the file or directory the link
// names and leave the link in place. A link that is absolute, leaves the
// project, dangles or loops is an error. So are a target whose name does
// not fit the install (see checkTargetName), a path that does not end at
// a regular file and a path that changes while the install runs. Global
// installs write under the user's home directory with ordinary path
// resolution.
func Install(r Renderer, s Skill, opts InstallOptions) (string, error) {
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.IsTTY == nil {
		opts.IsTTY = func() bool {
			f, ok := opts.Stdin.(*os.File)
			return ok && isatty.IsTerminal(f.Fd())
		}
	}

	dest, err := r.InstallPath(s, opts.Global)
	if err != nil {
		return "", err
	}
	rendered, err := r.Render(s)
	if err != nil {
		return "", err
	}

	if opts.DryRun {
		if _, err := fmt.Fprintf(opts.Stdout, "would write %s (%d bytes)\n", dest, len(rendered)); err != nil {
			return "", err
		}
		return dest, nil
	}

	var fsys installFS = hostFS{}
	name, target := dest, dest
	checkUnchanged := func() error { return nil }
	if !opts.Global {
		file, err := openProjectFile(dest)
		if err != nil {
			return "", err
		}
		defer file.close()
		fsys, name, target = file.dir, filepath.Base(file.target), file.target
		checkUnchanged = file.checkUnchanged
	}

	if !r.SingleFile() {
		shown := dest
		if target != dest {
			shown = fmt.Sprintf("%s (resolves to %s)", dest, target)
		}
		if err := checkOverwrite(fsys, name, shown, opts); err != nil {
			return "", err
		}
	}
	if err := checkUnchanged(); err != nil {
		return "", err
	}
	if r.SingleFile() {
		err = installSingleFile(fsys, name, rendered, s.Name)
	} else {
		err = writeFileAtomic(fsys, name, rendered)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", target, err)
	}
	return target, nil
}

// checkOverwrite returns an error if name exists and neither Force nor
// the user allows the install to replace it.
func checkOverwrite(fsys installFS, name, shown string, opts InstallOptions) error {
	exists, err := destinationExists(fsys, name)
	if err != nil {
		return fmt.Errorf("%s: %w", shown, err)
	}
	if !exists || opts.Force {
		return nil
	}
	if !opts.IsTTY() {
		return fmt.Errorf("%s exists; pass --force to overwrite", shown)
	}
	ok, err := confirmOverwrite(opts.Stdin, opts.Stdout, shown)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("aborted; %s left unchanged", shown)
	}
	return nil
}

// installFS is the set of file operations Install performs. *os.Root
// provides it for project installs; hostFS provides it for global ones.
type installFS interface {
	Stat(name string) (fs.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error)
	MkdirAll(name string, perm fs.FileMode) error
	Rename(oldname, newname string) error
	Remove(name string) error
}

// hostFS applies names to the host file system and follows symbolic
// links. Install uses it only for global installs, whose paths are
// under the user's home directory.
type hostFS struct{}

func (hostFS) Stat(name string) (fs.FileInfo, error) { return os.Stat(name) }

func (hostFS) ReadFile(name string) ([]byte, error) {
	// #nosec G304 -- name is computed from Renderer.InstallPath, bounded to known config-dir paths
	return os.ReadFile(name)
}

func (hostFS) OpenFile(name string, flag int, perm fs.FileMode) (*os.File, error) {
	// #nosec G304 -- name is computed from Renderer.InstallPath, bounded to known config-dir paths
	return os.OpenFile(name, flag, perm)
}

func (hostFS) MkdirAll(name string, perm fs.FileMode) error { return os.MkdirAll(name, perm) }

func (hostFS) Rename(oldname, newname string) error { return os.Rename(oldname, newname) }

func (hostFS) Remove(name string) error { return os.Remove(name) }

// projectFile is the install file of a project install. All work on the
// file goes through dir, which stays the same directory even if a
// component of the path to it is replaced while the install runs.
type projectFile struct {
	root   *os.Root // project directory
	dir    *os.Root // directory that holds the file
	dest   string   // install path
	target string   // link-free path that dest resolves to
}

// openProjectFile resolves dest in the working directory and opens the
// directory that holds the file, creating it if needed.
func openProjectFile(dest string) (*projectFile, error) {
	if !filepath.IsLocal(dest) {
		return nil, fmt.Errorf("install path %s is outside the project directory", dest)
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return nil, fmt.Errorf("opening project directory: %w", err)
	}
	target, dir, err := openTarget(root, dest)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &projectFile{root: root, dir: dir, dest: dest, target: target}, nil
}

func openTarget(root *os.Root, dest string) (string, *os.Root, error) {
	target, err := resolveProjectPath(root, dest)
	if err != nil {
		return "", nil, err
	}
	if err := checkTargetName(dest, target); err != nil {
		return "", nil, err
	}
	parent := filepath.Dir(target)
	if err := root.MkdirAll(parent, 0o750); err != nil {
		return "", nil, fmt.Errorf("creating %s: %w", parent, err)
	}
	dir, err := root.OpenRoot(parent)
	if err != nil {
		return "", nil, fmt.Errorf("opening %s: %w", parent, err)
	}
	return target, dir, nil
}

func (f *projectFile) close() {
	_ = f.dir.Close()
	_ = f.root.Close()
}

// checkUnchanged resolves the install path again and returns an error if
// it no longer leads to the same file name in the directory opened as dir.
func (f *projectFile) checkUnchanged() error {
	target, err := resolveProjectPath(f.root, f.dest)
	if err != nil {
		return err
	}
	changed := fmt.Errorf("%s changed during the install; nothing was written, so check the path and rerun", f.dest)
	if target != f.target {
		return changed
	}
	opened, err := f.dir.Stat(".")
	if err != nil {
		return fmt.Errorf("inspecting %s: %w", filepath.Dir(target), err)
	}
	current, err := f.root.Stat(filepath.Dir(target))
	if err != nil || !os.SameFile(opened, current) {
		return changed
	}
	info, err := f.dir.Lstat(filepath.Base(target))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return changed
	}
	return nil
}

// checkTargetName returns an error unless target has the same skill file
// name as dest. A per-file install, which replaces the whole file, can
// then go through a link only to a file named for the same skill. A
// single-file install is refused only for a SKILL.md or .mdc target. It
// follows a link to any other file, such as CLAUDE.md or
// .claude/rules/team.md, and changes only its own section there.
func checkTargetName(dest, target string) error {
	own := skillFileName(dest)
	if skillFileName(target) == own {
		return nil
	}
	want := "whose path ends in " + own
	if own == "" {
		want = "that is not a SKILL.md or .mdc file"
	}
	return fmt.Errorf("%s resolves to %s, which another agent, skill or rule may use; remove the link or point it"+
		" at a file %s, then rerun", dest, target, want)
}

// skillFileName returns <skill>/SKILL.md or <skill>.mdc if path ends in
// such a name, in any letter case because some file systems ignore it.
// It returns "" for other files, such as AGENTS.md.
func skillFileName(path string) string {
	base := filepath.Base(path)
	if strings.EqualFold(base, "SKILL.md") {
		return filepath.Join(filepath.Base(filepath.Dir(path)), base)
	}
	if strings.EqualFold(filepath.Ext(base), ".mdc") {
		return base
	}
	return ""
}

// pathStep is one path component that resolveProjectPath has yet to
// visit. For a component that comes from a symbolic link, link is the
// path of that link and linkTarget is its content.
type pathStep struct {
	name, link, linkTarget string
}

func pathSteps(path, link, linkTarget string) []pathStep {
	var steps []pathStep
	for name := range strings.SplitSeq(path, string(filepath.Separator)) {
		if name != "" && name != "." {
			steps = append(steps, pathStep{name: name, link: link, linkTarget: linkTarget})
		}
	}
	return steps
}

// resolveProjectPath follows the symbolic links in dest and returns the
// link-free path it names, relative to root. It inspects every component
// through root and never resolves a path on the host file system.
// Trailing components of dest that do not exist yet are kept for the
// caller to create.
func resolveProjectPath(root *os.Root, dest string) (string, error) {
	steps := pathSteps(dest, "", "")
	resolved := "."
	links := 0
	for len(steps) > 0 {
		step := steps[0]
		steps = steps[1:]
		if step.name == ".." {
			if resolved == "." {
				return "", fmt.Errorf("%s links to %s, which leaves the project directory; point the link at a path"+
					" inside the project or replace it with a regular file or directory, then rerun", step.link, step.linkTarget)
			}
			resolved = filepath.Dir(resolved)
			continue
		}

		name := filepath.Join(resolved, step.name)
		info, err := root.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist) && step.link != "":
			return "", fmt.Errorf("%s links to %s, which does not exist; create the target or remove the link, then rerun",
				step.link, step.linkTarget)
		case errors.Is(err, fs.ErrNotExist):
			for _, rest := range steps {
				name = filepath.Join(name, rest.name)
			}
			return name, nil
		case err != nil:
			return "", fmt.Errorf("inspecting %s: %w", name, err)
		case info.Mode()&fs.ModeSymlink != 0:
			linkTarget, err := root.Readlink(name)
			if err != nil {
				return "", fmt.Errorf("reading link %s: %w", name, err)
			}
			if filepath.IsAbs(linkTarget) {
				return "", fmt.Errorf("%s links to the absolute path %s; use a relative link to a path"+
					" inside the project, then rerun", name, linkTarget)
			}
			if links++; links > maxProjectLinks {
				return "", fmt.Errorf("%s passes through more than %d symbolic links, which usually means a loop;"+
					" point the link at a path inside the project that is not a link, then rerun", dest, maxProjectLinks)
			}
			steps = append(pathSteps(linkTarget, name, linkTarget), steps...)
		case len(steps) > 0 && !info.IsDir():
			if step.link != "" {
				return "", fmt.Errorf("%s links to %s, which is not a directory; point the link at a directory"+
					" inside the project, then rerun", step.link, step.linkTarget)
			}
			return "", fmt.Errorf("%s is not a directory; move it aside, then rerun", name)
		default:
			resolved = name
		}
	}

	info, err := root.Lstat(resolved)
	if err != nil {
		return "", fmt.Errorf("inspecting %s: %w", resolved, err)
	}
	if info.Mode().IsRegular() {
		return resolved, nil
	}
	if resolved != dest {
		return "", fmt.Errorf("%s resolves to %s, which is not a regular file; point the link at a regular file"+
			" inside the project, then rerun", dest, resolved)
	}
	return "", fmt.Errorf("%s is not a regular file; move it aside, then rerun", dest)
}

// destinationExists reports whether dest exists. os.IsNotExist returns
// (false, nil); any other stat error surfaces so the caller never
// silently clobbers a file it couldn't inspect.
func destinationExists(fsys installFS, dest string) (bool, error) {
	_, err := fsys.Stat(dest)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("inspecting file: %w", err)
	}
}

// writeFileAtomic creates parent dirs as needed and writes content
// to dest via a sibling tempfile + rename. An existing dest keeps its
// permission bits; a new one gets mode 0600.
func writeFileAtomic(fsys installFS, dest string, content []byte) error {
	if err := fsys.MkdirAll(filepath.Dir(dest), 0o750); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(dest), err)
	}
	info, err := fsys.Stat(dest)
	exists := err == nil
	if !exists && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("inspecting file: %w", err)
	}
	tmpPath := dest + ".tmp." + rand.Text()
	tmp, err := fsys.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("opening tempfile: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = fsys.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing tempfile %s: %w", tmpPath, err)
	}
	if exists {
		if err := tmp.Chmod(info.Mode().Perm()); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("setting mode of tempfile %s: %w", tmpPath, err)
		}
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing tempfile %s: %w", tmpPath, err)
	}
	if err := fsys.Rename(tmpPath, dest); err != nil {
		return fmt.Errorf("renaming %s -> %s: %w", tmpPath, dest, err)
	}
	cleanup = false
	return nil
}

// installSingleFile splices section into the existing file at dest,
// creating the file if it does not exist. The write is atomic, and a
// file with malformed section markers is left unchanged.
func installSingleFile(fsys installFS, dest string, section []byte, skillName string) error {
	existing, err := fsys.ReadFile(dest)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading file: %w", err)
	}
	merged, err := spliceSection(existing, section, skillName)
	if err != nil {
		return err
	}
	return writeFileAtomic(fsys, dest, merged)
}

// marker is a section marker line. start is the offset of the marker in
// the file, and end is the offset after its line end.
type marker struct {
	text       string
	start, end int
}

// sectionMarkers returns the section markers of all skills in doc. A
// marker fills a whole line, so a line that quotes one in other text is
// not a marker. Up to maxMarkerIndent spaces before it, blanks after it
// and a byte order mark at the start of doc are allowed. A line indented
// with more spaces or a tab belongs to a Markdown code block and is not
// a marker.
func sectionMarkers(doc []byte) []marker {
	var markers []marker
	body := bytes.TrimPrefix(doc, []byte("\ufeff"))
	end := len(doc) - len(body)
	for line := range bytes.Lines(body) {
		start := end
		end += len(line)
		text := strings.TrimLeft(string(line), " ")
		indent := len(line) - len(text)
		text = strings.TrimRightFunc(text, unicode.IsSpace)
		if indent <= maxMarkerIndent &&
			(strings.HasPrefix(text, sectionBeginPrefix) || strings.HasPrefix(text, sectionEndPrefix)) &&
			strings.HasSuffix(text, sectionSuffix) {
			markers = append(markers, marker{text: text, start: start + indent, end: end})
		}
	}
	return markers
}

// spliceSection inserts section into existing. If existing holds one
// section block for skillName (a BEGIN marker followed by an END
// marker), that block is replaced; if it holds neither marker, section
// is appended (with a leading blank line if existing has content).
// Any other marker layout returns an error, because replacing between
// mismatched markers would delete text outside the managed section.
func spliceSection(existing, section []byte, skillName string) ([]byte, error) {
	beginText := sectionBeginPrefix + skillName + sectionSuffix
	endText := sectionEndPrefix + skillName + sectionSuffix

	markers := sectionMarkers(existing)
	var begins, ends []int // indexes in markers
	for i, m := range markers {
		switch m.text {
		case beginText:
			begins = append(begins, i)
		case endText:
			ends = append(ends, i)
		}
	}
	if len(begins) == 0 && len(ends) == 0 {
		var buf bytes.Buffer
		buf.Write(existing)
		if len(existing) > 0 && existing[len(existing)-1] != '\n' {
			buf.WriteByte('\n')
		}
		if len(existing) > 0 {
			buf.WriteByte('\n')
		}
		buf.Write(section)
		return buf.Bytes(), nil
	}
	if len(begins) != 1 || len(ends) != 1 {
		return nil, markerError(skillName,
			fmt.Sprintf("found %d BEGIN and %d END markers for skill %s", len(begins), len(ends), skillName))
	}
	begin, end := begins[0], ends[0]
	if end < begin {
		return nil, markerError(skillName,
			fmt.Sprintf("the END marker for skill %s precedes its BEGIN marker", skillName))
	}
	if end != begin+1 {
		return nil, markerError(skillName,
			fmt.Sprintf("the section for skill %s contains a marker of another skill", skillName))
	}
	var buf bytes.Buffer
	buf.Write(existing[:markers[begin].start])
	buf.Write(section)
	buf.Write(existing[markers[end].end:])
	return buf.Bytes(), nil
}

func markerError(skillName, problem string) error {
	return fmt.Errorf("%s; edit the file so skill %s has one BEGIN marker followed by one END marker,"+
		" or remove the stray markers, then rerun", problem, skillName)
}

// confirmOverwrite reads a y/N response from in.
func confirmOverwrite(in io.Reader, out io.Writer, dest string) (bool, error) {
	if _, err := fmt.Fprintf(out, "overwrite %s? [y/N] ", dest); err != nil {
		return false, err
	}
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return false, fmt.Errorf("reading overwrite confirmation: %w", err)
		}
		return false, nil
	}
	ans := strings.TrimSpace(strings.ToLower(scanner.Text()))
	return ans == "y" || ans == "yes", nil
}
