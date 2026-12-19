//go:build !race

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

// The race detector makes sync.Pool drop items at random, which changes
// allocation totals between runs, so this file builds without it.

package jyaml_test

import (
	"errors"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
)

// TestUnmarshalAllocatesLessThanStreamingDecode guards the direct decode.
// Decoding through a json.Decoder copies the converted JSON into a growing
// buffer; jyaml.Unmarshal must stay well below that cost. Long scripts make
// that copy a large share of the total, so the bound has room for noise.
func TestUnmarshalAllocatesLessThanStreamingDecode(t *testing.T) {
	data := templatesYAML(100, 10)
	const runs = 20

	streaming := bytesPerOp(t, runs, func() error {
		var env v1alpha1.Environment
		return yaml.Unmarshal(data, &env)
	})
	direct := bytesPerOp(t, runs, func() error {
		_, err := jyaml.Unmarshal[v1alpha1.Environment](data)
		return err
	})

	ratio := float64(direct) / float64(streaming)
	t.Logf("streaming %d B/op, direct %d B/op, ratio %.3f", streaming, direct, ratio)
	assert.Less(t, ratio, 0.85, "jyaml.Unmarshal should allocate at least 15 percent fewer bytes than the streaming decode")
}

// TestUnmarshalParsesMalformedInputOnce checks that a YAML syntax error
// is reported from the first parse instead of parsing the input again.
func TestUnmarshalParsesMalformedInputOnce(t *testing.T) {
	data := append(templatesYAML(100, 1), "    - name: broken\n      env: [unclosed\n"...)
	const runs = 20

	streaming := bytesPerOp(t, runs, func() error {
		var env v1alpha1.Environment
		return wantError(yaml.Unmarshal(data, &env))
	})
	direct := bytesPerOp(t, runs, func() error {
		_, err := jyaml.Unmarshal[v1alpha1.Environment](data)
		return wantError(err)
	})

	ratio := float64(direct) / float64(streaming)
	t.Logf("streaming %d B/op, direct %d B/op, ratio %.3f", streaming, direct, ratio)
	assert.Less(t, ratio, 1.25, "malformed input should be parsed once")
}

func wantError(err error) error {
	if err == nil {
		return errors.New("decode succeeded, want a syntax error")
	}
	return nil
}

// bytesPerOp returns the bytes fn allocates per call. Garbage collection
// is off while it measures, so pooled buffers are not dropped and
// reallocated partway through.
func bytesPerOp(t *testing.T, runs uint64, fn func() error) uint64 {
	t.Helper()
	require.NoError(t, fn()) // warm caches outside the measurement
	var before, after runtime.MemStats
	runtime.GC()
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	runtime.ReadMemStats(&before)
	for range runs {
		require.NoError(t, fn())
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / runs
}
