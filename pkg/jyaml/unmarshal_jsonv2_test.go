//go:build go1.27 && goexperiment.jsonv2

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

// This file holds the checks that depend on json/v2 behind encoding/json.

package jyaml_test

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/pkg/jyaml"
)

// fromText keeps the JSON text that UnmarshalJSONFrom reads.
// json.Unmarshal calls UnmarshalJSONFrom; sigs.k8s.io/yaml looks only for
// UnmarshalJSON and UnmarshalText.
type fromText string

func (f *fromText) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	v, err := dec.ReadValue()
	if err != nil {
		return err
	}
	*f = fromText(v)
	return nil
}

type fromTextDoc struct {
	V     fromText            `json:"v"`
	ByKey map[string]fromText `json:"byKey"`
}

var jsonFromTargets = []parityTarget{
	{"fromText", parityMismatch[fromText]},
	{"*fromText", parityMismatch[*fromText]},
	{"fromTextDoc", parityMismatch[fromTextDoc]},
	{"promotedDoc[fromText]", parityMismatch[promotedDoc[fromText]]},
}

func TestUnmarshalParityJSONFrom(t *testing.T) {
	for _, tc := range parityInputs {
		t.Run(tc.name, func(t *testing.T) {
			for _, strict := range []bool{false, true} {
				for _, target := range jsonFromTargets {
					assert.Empty(t, target.mismatch([]byte(tc.yaml), strict), "%s strict=%t", target.name, strict)
				}
			}
		})
	}
}

// TestUnmarshalJSONFrom pins, with literal values, decodes into types with
// UnmarshalJSONFrom.
func TestUnmarshalJSONFrom(t *testing.T) {
	for _, doc := range []string{"", "null\n", "# comment\n"} {
		t.Run(fmt.Sprintf("null document %q", doc), func(t *testing.T) {
			got, err := jyaml.Unmarshal[fromText](doc)
			require.NoError(t, err)
			assert.Equal(t, fromText(""), got)
		})
	}
	t.Run("number into a field", func(t *testing.T) {
		got, err := jyaml.Unmarshal[fromTextDoc]("v: 3.141592653589793\n")
		require.NoError(t, err)
		assert.Equal(t, fromText(`"3.1415927"`), got.V)
	})
	t.Run("scalars into map values", func(t *testing.T) {
		got, err := jyaml.Unmarshal[fromTextDoc]("byKey: {a: 3.141592653589793, b: yes}\n")
		require.NoError(t, err)
		assert.Equal(t, map[string]fromText{"a": `"3.1415927"`, "b": `"true"`}, got.ByKey)
	})
	t.Run("top-level number", func(t *testing.T) {
		got, err := jyaml.Unmarshal[fromText]("3.141592653589793\n")
		require.NoError(t, err)
		assert.Equal(t, fromText(`"3.1415927"`), got)
	})
	t.Run("mapping into a promoted field", func(t *testing.T) {
		got, err := jyaml.Unmarshal[promotedDoc[fromText]]("value: {label: 5}\n")
		require.NoError(t, err)
		assert.Equal(t, fromText(`{"label":"5"}`), got.Value)
	})
}

// TestUnmarshalJSONv2FieldResolution pins, with literal values, decodes
// where json/v2 and the conversion resolve a field differently.
func TestUnmarshalJSONv2FieldResolution(t *testing.T) {
	t.Run("number into a named pointer to a type that rejects strings", func(t *testing.T) {
		// The conversion turns the number into a string; json.Unmarshal
		// passes it to UnmarshalJSON through the named pointer.
		_, err := jyaml.Unmarshal[namedPointerDoc]("num: 5\n")
		require.ErrorIs(t, err, errWantNumber)
		assert.Equal(t, `error unmarshaling JSON: while decoding JSON: strictNum: want a number, got "5"`, err.Error())
	})
	t.Run("case-folded key of a case:strict pointer field", func(t *testing.T) {
		// The conversion allocates the field it resolves the key to.
		// json.Unmarshal then skips the key.
		got, err := jyaml.Unmarshal[caseStrictDoc]("NAME: x\n")
		require.NoError(t, err)
		empty := ""
		assert.Equal(t, caseStrictDoc{Name: &empty}, got)
	})
}
