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

// Package envcache reads and writes the per-environment cache file that
// every provider keeps, and builds the standard status conditions stored in
// it.
package envcache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

// Conditions returns the four standard conditions (Available, Progressing,
// Degraded, Terminated, in that order) with trueType set to True and the
// others False. The reason and message go on the True condition, and also on
// Terminated whenever reason is not empty.
func Conditions(trueType, reason, message string) []metav1.Condition {
	now := time.Now()
	types := []string{
		v1alpha1.ConditionAvailable,
		v1alpha1.ConditionProgressing,
		v1alpha1.ConditionDegraded,
		v1alpha1.ConditionTerminated,
	}
	conditions := make([]metav1.Condition, 0, len(types))
	for _, t := range types {
		c := metav1.Condition{
			Type:               t,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Time{Time: now},
		}
		if t == trueType {
			c.Status = metav1.ConditionTrue
		}
		// Propagate reason/message to the true condition and to ConditionTerminated
		// (preserving original behavior where degraded/progressing set reason on Terminated)
		if t == trueType || (t == v1alpha1.ConditionTerminated && reason != "") {
			c.Reason = reason
			c.Message = message
		}
		conditions = append(conditions, c)
	}
	return conditions
}

// Write stores env as YAML at path, creating the parent directory. It
// replaces the file atomically (replaceFile), so a reader, or a process
// killed during the write, finds the previous content or the new one and
// never an empty or partial file; a failed write leaves the previous file
// as it was. The file is left at mode 0600, whatever the mode of the file
// it replaces and the umask.
func Write(env *v1alpha1.Environment, path string) error {
	data, err := yaml.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal env cache: %w", err)
	}

	// Ensure the parent directory exists
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return fmt.Errorf("create env cache directory: %w", err)
	}

	if err := replaceFile(path, data); err != nil {
		return fmt.Errorf("write env cache %s: %w", path, err)
	}
	return nil
}

// replaceFile writes data to a new temp file in path's directory, syncs and
// closes it, sets its mode to 0600 and renames it over path. On any error
// it removes the temp file. Its errors leave out the temp file's name, which
// is random and no longer exists.
func replaceFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", osCause(err))
	}
	tmp := f.Name()
	fail := func(op string, err error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%s: %w", op, osCause(err))
	}
	if _, err := f.Write(data); err != nil {
		return fail("write temp file", err)
	}
	if err := f.Sync(); err != nil {
		return fail("sync temp file", err)
	}
	if err := f.Close(); err != nil {
		return fail("close temp file", err)
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		return fail("set temp file permissions", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fail("rename temp file", err)
	}
	return nil
}

// osCause returns the error inside err's *fs.PathError or *os.LinkError, or
// err itself.
func osCause(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return linkErr.Err
	}
	return err
}

// Read loads the environment stored at path.
func Read(path string) (*v1alpha1.Environment, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is the caller's cache file
	if err != nil {
		return nil, fmt.Errorf("read env cache: %w", err)
	}

	var env v1alpha1.Environment
	if err := yaml.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("parse env cache %s: %w", path, err)
	}
	return &env, nil
}

// ReadConditions returns the status conditions stored at path. It returns an
// empty, non-nil slice when the file holds no conditions or cannot be read.
func ReadConditions(path string) ([]metav1.Condition, error) {
	env, err := Read(path)
	if err != nil {
		return []metav1.Condition{}, err
	}

	if len(env.Status.Conditions) == 0 {
		return []metav1.Condition{}, nil
	}

	return env.Status.Conditions, nil
}
