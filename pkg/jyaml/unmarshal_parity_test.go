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

package jyaml_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
)

// parityDoc covers the field kinds whose decoding differs between a
// target-aware and an untargeted YAML to JSON conversion.
type parityDoc struct {
	ParityEmbedded

	Name     string                 `json:"name"`
	Version  string                 `json:"version"`
	Count    int                    `json:"count"`
	Ratio    float64                `json:"ratio"`
	Enabled  bool                   `json:"enabled"`
	Quoted   int                    `json:"quoted,string"`
	Ptr      *string                `json:"ptr"`
	Tags     []string               `json:"tags"`
	Pair     [2]string              `json:"pair"`
	Labels   map[string]string      `json:"labels"`
	ByNumber map[json.Number]string `json:"byNumber"`
	Any      any                    `json:"any"`
	Raw      json.RawMessage        `json:"raw"`
	Child    *parityDoc             `json:"child"`
	Children []parityDoc            `json:"children"`
}

type ParityEmbedded struct {
	Promoted string `json:"promoted"`
}

// numberDoc holds a json.Number field.
type numberDoc struct {
	Name string      `json:"name"`
	Num  json.Number `json:"num"`
}

// nestedNumberDoc reaches json.Number only through a pointer, a slice
// and a map value.
type nestedNumberDoc struct {
	Name  string `json:"name"`
	Inner *struct {
		Values []map[string]json.Number `json:"values"`
	} `json:"inner"`
}

// treeDoc is self-referential.
type treeDoc struct {
	Name     string     `json:"name"`
	Children []*treeDoc `json:"children"`
}

// The types below decode differently through sigs.k8s.io/yaml, which
// walks the target type with its own copy of an older encoding/json, and
// through json.Unmarshal of the untargeted conversion.

// lenient keeps the text form of any JSON scalar.
type lenient string

func (l *lenient) UnmarshalJSON(data []byte) error {
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*l = lenient(fmt.Sprint(v))
	return nil
}

// lenientList keeps the text forms of a JSON array of scalars.
type lenientList []string

func (l *lenientList) UnmarshalJSON(data []byte) error {
	var vs []any
	if err := json.Unmarshal(data, &vs); err != nil {
		return err
	}
	out := make(lenientList, len(vs))
	for i, v := range vs {
		out[i] = fmt.Sprint(v)
	}
	*l = out
	return nil
}

type lenientHolder struct {
	Value lenient `json:"value"`
}

// lenientMapDoc holds types with a pointer-receiver UnmarshalJSON in map
// values, which have no address.
type lenientMapDoc struct {
	ByKey  map[string]lenient       `json:"byKey"`
	Nested map[string]lenientHolder `json:"nested"`
	Lists  map[string]lenientList   `json:"lists"`
}

type versionInner struct {
	Count int `json:"Version"`
}

// embedDoc embeds a struct of an unexported type.
type embedDoc struct {
	versionInner

	Version string `json:"version"`
}

type nameInner struct {
	Name string
}

// ptrDoc embeds a struct of an unexported type next to a pointer field.
type ptrDoc struct {
	nameInner

	Alias *string `json:"name"`
}

// semicolonTagDoc has a tag name with a semicolon.
type semicolonTagDoc struct {
	X string `json:"a;b"`
	Y int    `json:"x"`
}

// symbolTagDoc has a tag name with a non-ASCII symbol.
type symbolTagDoc struct {
	E string `json:"€"`
	F int    `json:"e"`
}

type embedOptionInner struct {
	Count int `json:"count"`
}

// embedOptionDoc embeds a named field with the embed tag option.
type embedOptionDoc struct {
	Inner embedOptionInner `json:",embed"`
	Count string           `json:"Count"`
}

type PromotedInner[T any] struct {
	Label string `json:"label"`
	Value T      `json:"value"`
}

// promotedDoc promotes a field of type T from an embedded struct.
type promotedDoc[T any] struct {
	PromotedInner[T]

	Name string `json:"name"`
}

// labelInt is a struct whose label field is not a string.
type labelInt struct {
	Label int `json:"label"`
}

type FoldDepthInner struct {
	Label string `json:"label"`
	Code  int    `json:"META"`
}

// foldDepthDoc has two names that differ only in case, at two depths.
type foldDepthDoc struct {
	FoldDepthInner

	Meta map[string]any `json:"meta"`
}

// rawJSON keeps the JSON text it decodes.
type rawJSON string

func (r *rawJSON) UnmarshalJSON(data []byte) error {
	*r = rawJSON(data)
	return nil
}

// unnamedMethodDoc has a field of an unnamed struct type that gains
// UnmarshalJSON from an embedded field.
type unnamedMethodDoc struct {
	Wrapped struct {
		rawJSON

		Name string `json:"name"`
	} `json:"wrapped"`
}

// lenientP is a named pointer type. It has no methods of its own.
type lenientP *lenient

// errWantNumber is the error strictNum returns for a JSON string.
var errWantNumber = errors.New("strictNum: want a number")

// strictNum keeps the text of any JSON value but a string.
type strictNum string

func (s *strictNum) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return fmt.Errorf("%w, got %s", errWantNumber, data)
	}
	*s = strictNum(data)
	return nil
}

type strictNumP *strictNum

// namedPointerDoc reaches types with UnmarshalJSON through named pointer
// types.
type namedPointerDoc struct {
	P lenientP   `json:"p"`
	N strictNumP `json:"num"`
}

// caseStrictDoc has a pointer field with the case:strict tag option.
type caseStrictDoc struct {
	Name *string `json:"name,case:strict"`
}

// caseIgnoreDoc has a pointer field with the case:ignore tag option.
type caseIgnoreDoc struct {
	Name *string `json:"name,case:ignore"`
}

// formatOptionDoc has a field with the format tag option.
type formatOptionDoc struct {
	Data []byte `json:"data,format:hex"`
}

// RecEmbed embeds a pointer to its own type.
type RecEmbed struct {
	*RecEmbed

	Name string `json:"name"`
}

// MutA and MutB embed pointers to each other.
type MutA struct {
	*MutB

	Name string `json:"name"`
}

type MutB struct {
	*MutA

	Count int `json:"count"`
}

// decodeFunc is the signature shared by the jyaml and reference decoders.
type decodeFunc[T any] func(data []byte) (T, error)

// reference decodes with sigs.k8s.io/yaml, the streaming path jyaml
// must match.
func reference[T any](strict bool) decodeFunc[T] {
	return func(data []byte) (T, error) {
		var out T
		var err error
		if strict {
			err = yaml.UnmarshalStrict(data, &out)
		} else {
			err = yaml.Unmarshal(data, &out)
		}
		if err != nil {
			return *new(T), err
		}
		return out, nil
	}
}

func subject[T any](strict bool) decodeFunc[T] {
	return func(data []byte) (T, error) {
		if strict {
			return jyaml.UnmarshalStrict[T](data)
		}
		return jyaml.Unmarshal[T](data)
	}
}

// errorChain lists the dynamic type of err and of every error it wraps.
func errorChain(err error) []string {
	var chain []string
	for err != nil {
		chain = append(chain, fmt.Sprintf("%T", err))
		err = errors.Unwrap(err)
	}
	return chain
}

// outcome is the comparable result of one decode.
type outcome[T any] struct {
	value   T
	err     string
	errType []string
}

func decodeOutcome[T any](decode decodeFunc[T], data []byte) outcome[T] {
	value, err := decode(data)
	o := outcome[T]{value: value, errType: errorChain(err)}
	if err != nil {
		o.err = err.Error()
	}
	return o
}

func (o outcome[T]) equal(other outcome[T]) bool {
	return o.err == other.err &&
		assert.ObjectsAreEqual(o.errType, other.errType) &&
		assert.ObjectsAreEqual(o.value, other.value)
}

// referenceSamples bounds how often a mismatch is checked against the
// reference again. The reference converter ranges over Go maps, so when
// two YAML keys convert to the same JSON key, or two map keys are
// unsupported, its value or error text depends on iteration order.
const referenceSamples = 256

// parityMismatch returns a description of how the jyaml outcome differs
// from every outcome the reference produced, or "" when the reference
// produced the same outcome at least once.
func parityMismatch[T any](data []byte, strict bool) string {
	got := decodeOutcome(subject[T](strict), data)
	want := decodeOutcome(reference[T](strict), data)
	if got.equal(want) {
		return ""
	}
	for range referenceSamples {
		if got.equal(decodeOutcome(reference[T](strict), data)) {
			return ""
		}
	}
	return fmt.Sprintf("want value %s, error %q %v\ngot  value %s, error %q %v",
		describe(want.value), want.err, want.errType, describe(got.value), got.err, got.errType)
}

// describe formats v with %#v, followed by its JSON encoding, which shows
// the values behind pointers.
func describe(v any) string {
	s := fmt.Sprintf("%#v", v)
	if b, err := json.Marshal(v); err == nil {
		s += " " + string(b)
	}
	return s
}

// parityTarget names a decode target type for the parity checks.
type parityTarget struct {
	name     string
	mismatch func(data []byte, strict bool) string
}

var parityTargets = []parityTarget{
	{"parityDoc", parityMismatch[parityDoc]},
	{"numberDoc", parityMismatch[numberDoc]},
	{"nestedNumberDoc", parityMismatch[nestedNumberDoc]},
	{"treeDoc", parityMismatch[treeDoc]},
	{"lenientMapDoc", parityMismatch[lenientMapDoc]},
	{"embedDoc", parityMismatch[embedDoc]},
	{"ptrDoc", parityMismatch[ptrDoc]},
	{"semicolonTagDoc", parityMismatch[semicolonTagDoc]},
	{"symbolTagDoc", parityMismatch[symbolTagDoc]},
	{"embedOptionDoc", parityMismatch[embedOptionDoc]},
	{"promotedDoc[map]", parityMismatch[promotedDoc[map[string]any]]},
	{"promotedDoc[any]", parityMismatch[promotedDoc[any]]},
	{"promotedDoc[labelInt]", parityMismatch[promotedDoc[labelInt]]},
	{"promotedDoc[rawJSON]", parityMismatch[promotedDoc[rawJSON]]},
	{"foldDepthDoc", parityMismatch[foldDepthDoc]},
	{"unnamedMethodDoc", parityMismatch[unnamedMethodDoc]},
	{"lenient", parityMismatch[lenient]},
	{"lenientP", parityMismatch[lenientP]},
	{"[]lenientP", parityMismatch[[]lenientP]},
	{"namedPointerDoc", parityMismatch[namedPointerDoc]},
	{"caseStrictDoc", parityMismatch[caseStrictDoc]},
	{"caseIgnoreDoc", parityMismatch[caseIgnoreDoc]},
	{"formatOptionDoc", parityMismatch[formatOptionDoc]},
	{"RecEmbed", parityMismatch[RecEmbed]},
	{"MutA", parityMismatch[MutA]},
	{"map", parityMismatch[map[string]any]},
	{"any", parityMismatch[any]},
	{"string", parityMismatch[string]},
	{"environment", parityMismatch[v1alpha1.Environment]},
}

var envTargets = []parityTarget{
	{"environment", parityMismatch[v1alpha1.Environment]},
	{"map", parityMismatch[map[string]any]},
}

// parityInputs is the shared table for the parity test and the fuzz seed
// corpus.
var parityInputs = []struct {
	name string
	yaml string
}{
	{"anchors and aliases", "name: &n shared\ntags: [*n, other]\nlabels: &l {a: x, b: y}\nchild: {name: *n, labels: *l}\n"},
	{"alias of a sequence", "tags: &t [a, b]\nchildren:\n  - tags: *t\n  - tags: *t\n"},
	{"merge key", "child: &c {name: base, count: 3, labels: {a: x}}\nchildren:\n  - <<: *c\n    count: 4\n"},
	{"merge key list", "child: &c {name: base}\nlabels: &l {a: x}\nchildren:\n  - <<: [*c, *l]\n    name: override\n"},
	{"merge of a scalar", "child: &c base\nchildren:\n  - <<: *c\n"},
	{"alias cycle", "tags: &t [*t]\n"},
	{"undefined alias", "name: *missing\n"},
	{"duplicate keys", "name: a\nname: b\n"},
	{"duplicate nested keys", "child:\n  count: 1\n  count: 2\n"},
	{"case-folded duplicate keys", "name: a\nNAME: b\n"},
	{"case-insensitive key", "NAME: upper\nCount: 2\n"},
	{"unknown field", "name: a\nextra: 1\n"},
	{"unknown nested field", "child:\n  name: a\n  extra: [1, 2]\n"},
	{"malformed flow sequence", "name: [a, b\n"},
	{"malformed indentation", "name: a\n  count: 2\n"},
	{"malformed tab indentation", "child:\n\tname: a\n"},
	{"malformed quoted scalar", "name: \"unterminated\n"},
	{"malformed mapping in sequence", "tags:\n  - a\n  b: c\n"},
	{"top-level scalar", "just a string\n"},
	{"top-level number", "42\n"},
	{"top-level sequence", "- a\n- b\n"},
	{"yes into string", "name: yes\n"},
	{"off into string", "name: off\n"},
	{"on into bool", "enabled: on\n"},
	{"y into bool", "enabled: y\n"},
	{"no into int", "count: no\n"},
	{"octal into string", "name: 0755\n"},
	{"octal into int", "count: 0755\n"},
	{"sexagesimal into string", "name: 1:30\n"},
	{"sexagesimal into int", "count: 1:30\n"},
	{"sexagesimal float into float", "ratio: 1:30.5\n"},
	{"hex into string", "name: 0x1F\n"},
	{"binary into string", "name: 0b101\n"},
	{"digit separators into int", "count: 1_000\n"},
	{"digit separators into string", "version: 1_000\n"},
	{"float into string", "version: 1.20\n"},
	{"long float into string", "version: 3.141592653589793\n"},
	{"exponent into string", "version: 1e3\n"},
	{"huge float into string", "version: 1e400\n"},
	{"uint64 into string", "name: 18446744073709551615\n"},
	{"int64 overflow into string", "name: -9223372036854775809\n"},
	{"int64 max into int", "count: 9223372036854775807\n"},
	{"nan into string", "name: .nan\n"},
	{"inf into string", "name: -.inf\n"},
	{"nan into float", "ratio: .nan\n"},
	{"nan into any", "any: .NaN\n"},
	{"null forms", "name: ~\nptr: null\nchild: Null\n"},
	{"number into pointer to string", "ptr: 12\n"},
	{"numbers into string slice", "tags: [1, true, 2.5]\n"},
	{"numbers into string array", "pair: [1, 2]\n"},
	{"numbers into string map", "labels: {a: 1, b: no, c: 0.5}\n"},
	{"number into nested string", "children:\n  - name: 7\n    child: {version: 1.5}\n"},
	{"number into promoted string", "promoted: 5\n"},
	{"string tag with quoted number", "quoted: \"5\"\n"},
	{"string tag with bare number", "quoted: 5\n"},
	{"raw message", "raw: {a: [1, yes]}\n"},
	{"raw message scalar", "raw: 0755\n"},
	{"any field", "any: {a: [1, 2.5, yes, ~]}\n"},
	{"sequence into string", "name: [a]\n"},
	{"mapping into string", "name: {a: b}\n"},
	{"non-string keys", "labels: {1: a, true: b, 1.5: c}\n"},
	{"uint64 key", "labels: {18446744073709551615: a}\n"},
	{"number keys into json.Number keys", "byNumber: {1.5: a, 3.141592653589793: b, 7: c}\n"},
	{"two unsupported keys", "labels: {18446744073709551615: a, 18446744073709551614: b}\n"},
	{"keys that convert to the same JSON key", "0: a\n0.0: b\n000.: \n000 : 001002\n"},
	{"null key", "labels: {~: a}\n"},
	{"sequence key", "? [a]\n: b\n"},
	{"mapping key", "? {a: b}\n: c\n"},
	{"explicit str tag", "name: !!str 123\ncount: !!int \"12\"\n"},
	{"explicit float tag", "version: !!float 1\n"},
	{"binary tag", "name: !!binary aGVsbG8=\n"},
	{"custom tag", "name: !custom value\n"},
	{"literal block scalar", "name: |\n  line one\n  line two\n"},
	{"stripped block scalar", "name: |-\n  line one\n  line two\n"},
	{"kept block scalar", "name: |+\n  line one\n\n\ncount: 1\n"},
	{"folded block scalar", "name: >\n  folded\n  text\n\n  next\n"},
	{"block scalar with indent indicator", "name: |2\n    indented\n  base\n"},
	{"multi-document", "name: first\n---\nname: second\n"},
	{"multi-document leading marker", "---\nname: first\n...\n---\nname: second\n"},
	{"multi-document malformed second", "name: first\n---\nname: [\n"},
	{"empty input", ""},
	{"whitespace only", "   \n\n"},
	{"comment only", "# nothing here\n"},
	{"document marker only", "---\n"},
	{"top-level null", "null\n"},
	{"directive", "%YAML 1.1\n---\nname: a\n"},
	{"json input", "{\"name\": \"a\", \"count\": 2, \"tags\": [\"x\"]}"},
	{"json number into json.Number", "num: 3.141592653589793\n"},
	{"int into json.Number", "num: 7\n"},
	{"bool into json.Number", "num: yes\n"},
	{"nested json.Number", "inner: {values: [{a: 1.1, b: 2}, {c: 0.30000000000000004}]}\n"},
	{"tree", "name: root\nchildren:\n  - name: a\n    children: [{name: b}, {name: 3}]\n"},
	{"scalars into map values with UnmarshalJSON", "byKey: {a: 3.141592653589793, b: 18446744073709551615}\n"},
	{"scalar into struct in a map value", "nested: {x: {value: 3.141592653589793}}\n"},
	{"scalars into list with UnmarshalJSON in a map value", "lists: {a: [3.141592653589793, yes]}\n"},
	{"key of an unexported embedded struct", "Version: 5\n"},
	{"string key of an unexported embedded struct", "Name: hello\n"},
	{"field name behind a tag with a semicolon", "X: 5\n"},
	{"field name behind a tag with a symbol", "E: 5\n"},
	{"key of a field embedded by tag option", "count: 5\n"},
	{"mapping into a promoted field", "value: {label: 5}\n"},
	{"case-folded key at two depths", "Meta: {label: 5}\n"},
	{"mapping into an unnamed struct with UnmarshalJSON", "wrapped: {name: 5}\n"},
	{"top-level float", "3.141592653589793\n"},
	{"top-level sequence of scalars", "[3.141592653589793, yes]\n"},
	{"number into a named pointer", "p: 3.141592653589793\n"},
	{"number into a named pointer to a type that rejects strings", "num: 5\n"},
	{"number into a field with UnmarshalJSONFrom", "v: 3.141592653589793\n"},
	{"hex string into a field with a format option", "data: 68ff\n"},
	{"environment with numeric strings", "apiVersion: holodeck.nvidia.com/v1alpha1\nkind: Environment\nmetadata:\n  name: 12\nspec:\n  provider: aws\n  nvidiaDriver:\n    install: true\n    branch: 560\n  kubernetes:\n    install: yes\n    version: 1.30\n"},
	{"environment with unknown field", "apiVersion: holodeck.nvidia.com/v1alpha1\nkind: Environment\nspec:\n  provider: aws\n  bogus: true\n"},
	{"environment with wrong type", "kind: Environment\nspec:\n  instance:\n    rootVolumeSizeGB: lots\n"},
}

func TestUnmarshalParity(t *testing.T) {
	for _, tc := range parityInputs {
		t.Run(tc.name, func(t *testing.T) {
			for _, strict := range []bool{false, true} {
				for _, target := range parityTargets {
					assert.Empty(t, target.mismatch([]byte(tc.yaml), strict), "%s strict=%t", target.name, strict)
				}
			}
		})
	}
}

func TestUnmarshalParityExamples(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "examples", "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			data, err := os.ReadFile(file) // #nosec G304 -- fixed test fixture path
			require.NoError(t, err)
			for _, strict := range []bool{false, true} {
				for _, target := range envTargets {
					assert.Empty(t, target.mismatch(data, strict), "%s strict=%t", target.name, strict)
				}
			}
		})
	}
}

func TestUnmarshalParityLargeFixture(t *testing.T) {
	for _, steps := range []int{1, 10} {
		t.Run(fmt.Sprintf("steps=%d", steps), func(t *testing.T) {
			data := templatesYAML(100, steps)
			require.Greater(t, len(data), fuzzInputLimit, "fixture must exceed the fuzz input cap")
			for _, strict := range []bool{false, true} {
				for _, target := range envTargets {
					assert.Empty(t, target.mismatch(data, strict), "%s strict=%t", target.name, strict)
				}
			}

			env, err := jyaml.Unmarshal[v1alpha1.Environment](data)
			require.NoError(t, err)
			require.Len(t, env.Spec.CustomTemplates, 100)
			for i, tpl := range env.Spec.CustomTemplates {
				assert.Equal(t, fmt.Sprintf("template-%03d", i), tpl.Name)
				assert.Equal(t, templateScript(i, steps), tpl.Inline)
				assert.Equal(t, 60+i, tpl.Timeout)
				assert.Equal(t, map[string]string{"TEMPLATE_INDEX": fmt.Sprint(i), "LOG_LEVEL": "info"}, tpl.Env)
			}
		})
	}
}

// TestUnmarshalScalarCoercion pins the target-aware conversion with
// literal values, so the parity tests above cannot pass against a
// reference that changed in the same way.
func TestUnmarshalScalarCoercion(t *testing.T) {
	ptr := func(s string) *string { return &s }
	tests := []struct {
		name string
		yaml string
		want parityDoc
	}{
		{"octal into string", "name: 0755\n", parityDoc{Name: "493"}},
		{"yes into string", "name: yes\n", parityDoc{Name: "true"}},
		{"off into string", "name: off\n", parityDoc{Name: "false"}},
		{"float into string keeps float32 precision", "version: 3.141592653589793\n", parityDoc{Version: "3.1415927"}},
		{"float into string drops trailing zero", "version: 1.20\n", parityDoc{Version: "1.2"}},
		{"nan into string", "name: .nan\n", parityDoc{Name: "NaN"}},
		{"sexagesimal stays a string", "name: 1:30\n", parityDoc{Name: "1:30"}},
		{"octal into int", "count: 0755\n", parityDoc{Count: 493}},
		{"number into pointer to string", "ptr: 12\n", parityDoc{Ptr: ptr("12")}},
		{"scalars into string slice", "tags: [1, true, 2.5]\n", parityDoc{Tags: []string{"1", "true", "2.5"}}},
		{"scalars into string map", "labels: {a: 1, b: no}\n", parityDoc{Labels: map[string]string{"a": "1", "b": "false"}}},
		{"duplicate key keeps the last value", "name: a\nname: b\n", parityDoc{Name: "b"}},
		{"case-folded duplicate keeps the exact match", "name: a\nNAME: b\n", parityDoc{Name: "a"}},
		{"merge key", "child: &c {name: base, count: 3}\nchildren:\n  - <<: *c\n    count: 4\n",
			parityDoc{Child: &parityDoc{Name: "base", Count: 3}, Children: []parityDoc{{Name: "base", Count: 4}}}},
		{"first document only", "name: first\n---\nname: second\n", parityDoc{Name: "first"}},
		{"empty input", "", parityDoc{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jyaml.Unmarshal[parityDoc](tc.yaml)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("float into json.Number keeps float32 precision", func(t *testing.T) {
		got, err := jyaml.Unmarshal[numberDoc]("num: 3.141592653589793\n")
		require.NoError(t, err)
		assert.Equal(t, json.Number("3.1415927"), got.Num)
	})
	t.Run("float into nested json.Number keeps float32 precision", func(t *testing.T) {
		got, err := jyaml.Unmarshal[nestedNumberDoc]("inner: {values: [{a: 3.141592653589793}]}\n")
		require.NoError(t, err)
		require.NotNil(t, got.Inner)
		assert.Equal(t, []map[string]json.Number{{"a": "3.1415927"}}, got.Inner.Values)
	})
}

// TestUnmarshalFieldResolution pins, with literal values, decodes where
// sigs.k8s.io/yaml and json.Unmarshal resolve a field differently.
func TestUnmarshalFieldResolution(t *testing.T) {
	for _, doc := range []string{"", "null\n", "# comment\n"} {
		t.Run(fmt.Sprintf("null document %q into a type with UnmarshalJSON", doc), func(t *testing.T) {
			got, err := jyaml.Unmarshal[lenient](doc)
			require.NoError(t, err)
			assert.Equal(t, lenient(""), got)
		})
	}
	t.Run("scalars into map values with UnmarshalJSON", func(t *testing.T) {
		got, err := jyaml.Unmarshal[lenientMapDoc]("byKey: {a: 3.141592653589793, b: 18446744073709551615}\n" +
			"nested: {x: {value: 3.141592653589793}}\nlists: {a: [3.141592653589793, yes]}\n")
		require.NoError(t, err)
		assert.Equal(t, lenientMapDoc{
			ByKey:  map[string]lenient{"a": "3.1415927", "b": "18446744073709551615"},
			Nested: map[string]lenientHolder{"x": {Value: "3.1415927"}},
			Lists:  map[string]lenientList{"a": {"3.1415927", "true"}},
		}, got)
	})
	t.Run("string key of an unexported embedded struct", func(t *testing.T) {
		got, err := jyaml.Unmarshal[ptrDoc]("Name: hello\n")
		require.NoError(t, err)
		alias := ""
		assert.Equal(t, ptrDoc{nameInner: nameInner{Name: "hello"}, Alias: &alias}, got)
	})
	t.Run("mapping into a promoted map", func(t *testing.T) {
		got, err := jyaml.Unmarshal[promotedDoc[map[string]any]]("value: {label: 5}\n")
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"label": "5"}, got.Value)
	})
	t.Run("number into a named pointer", func(t *testing.T) {
		got, err := jyaml.Unmarshal[namedPointerDoc]("p: 3.141592653589793\n")
		require.NoError(t, err)
		require.NotNil(t, got.P)
		assert.Equal(t, lenient("3.1415927"), *got.P)
	})
	t.Run("top-level named pointer", func(t *testing.T) {
		got, err := jyaml.Unmarshal[lenientP]("3.141592653589793\n")
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, lenient("3.1415927"), *got)
	})
	t.Run("sequence of named pointers", func(t *testing.T) {
		got, err := jyaml.Unmarshal[[]lenientP]("[3.141592653589793, yes]\n")
		require.NoError(t, err)
		require.Len(t, got, 2)
		require.NotNil(t, got[0])
		require.NotNil(t, got[1])
		assert.Equal(t, []lenient{"3.1415927", "true"}, []lenient{*got[0], *got[1]})
	})
	for _, tc := range []struct {
		name string
		got  func(string) (string, error)
	}{
		{"RecEmbed", func(y string) (string, error) {
			v, err := jyaml.Unmarshal[RecEmbed](y)
			return v.Name, err
		}},
		{"MutA", func(y string) (string, error) {
			v, err := jyaml.Unmarshal[MutA](y)
			return v.Name, err
		}},
	} {
		t.Run("number into a string field of recursively embedding "+tc.name, func(t *testing.T) {
			got, err := tc.got("name: 5\n")
			require.NoError(t, err)
			assert.Equal(t, "5", got)
		})
	}

	numberIntoString := []struct {
		name string
		yaml string
		got  func(string) (any, error)
	}{
		{"key of an unexported embedded struct", "Version: 5\n",
			func(y string) (any, error) { return jyaml.Unmarshal[embedDoc](y) }},
		{"field name behind a tag with a semicolon", "X: 5\n",
			func(y string) (any, error) { return jyaml.Unmarshal[semicolonTagDoc](y) }},
	}
	for _, tc := range numberIntoString {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.got(tc.yaml)
			var typeErr *json.UnmarshalTypeError
			require.ErrorAs(t, err, &typeErr)
			assert.Equal(t, "string", typeErr.Value)
			assert.Equal(t, reflect.TypeFor[int](), typeErr.Type)
		})
	}
}

func TestUnmarshalErrors(t *testing.T) {
	tests := []struct {
		name      string
		yaml      string
		wantErr   string
		wantChain []string
	}{
		{
			name:      "malformed input",
			yaml:      "name: [a, b\n",
			wantErr:   "error converting YAML to JSON: yaml: line 1: did not find expected ',' or ']'",
			wantChain: []string{"*fmt.wrapError", "*errors.errorString"},
		},
		{
			name:      "nan into float",
			yaml:      "ratio: .nan\n",
			wantErr:   "error converting YAML to JSON: json: unsupported value: NaN",
			wantChain: []string{"*fmt.wrapError", "*json.UnsupportedValueError"},
		},
		{
			name:      "sequence key",
			yaml:      "? [a]\n: b\n",
			wantErr:   "error converting YAML to JSON: yaml: invalid map key: []interface {}{\"a\"}",
			wantChain: []string{"*fmt.wrapError", "*errors.errorString"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jyaml.Unmarshal[parityDoc](tc.yaml)
			require.EqualError(t, err, tc.wantErr)
			assert.Equal(t, tc.wantChain, errorChain(err))
			assert.Equal(t, parityDoc{}, got)
		})
	}

	// encoding/json words this error differently with and without
	// GOEXPERIMENT=nojsonv2, so the text comes from the reference.
	t.Run("string into int", func(t *testing.T) {
		data := []byte("count: 1:30\n")
		_, wantErr := reference[parityDoc](false)(data)
		require.Error(t, wantErr)

		got, err := jyaml.Unmarshal[parityDoc](data)
		require.EqualError(t, err, wantErr.Error())
		assert.Equal(t, []string{"*fmt.wrapError", "*fmt.wrapError", "*json.UnmarshalTypeError"}, errorChain(err))
		var typeErr *json.UnmarshalTypeError
		require.ErrorAs(t, err, &typeErr)
		assert.Equal(t, "string", typeErr.Value)
		assert.Equal(t, reflect.TypeFor[int](), typeErr.Type)
		assert.Equal(t, "count", typeErr.Field)
		assert.Equal(t, parityDoc{}, got)
	})
	t.Run("strict rejects unknown fields", func(t *testing.T) {
		_, err := jyaml.UnmarshalStrict[parityDoc]("name: a\nextra: 1\n")
		require.EqualError(t, err, `error unmarshaling JSON: while decoding JSON: json: unknown field "extra"`)
	})
	t.Run("strict rejects duplicate keys", func(t *testing.T) {
		_, err := jyaml.UnmarshalStrict[parityDoc]("name: a\nname: b\n")
		require.EqualError(t, err, "error converting YAML to JSON: yaml: unmarshal errors:\n  line 2: key \"name\" already set in map")
	})
}

// TestUnmarshalResultSurvivesLaterDecodes checks that strings returned by
// one decode, including block scalars on both sides of 4 KiB, are not
// changed by later decodes.
func TestUnmarshalResultSurvivesLaterDecodes(t *testing.T) {
	linesPerScript := []int{1, 63, 64, 65, 150}
	firstYAML, firstWant := blockScalarsYAML('a', linesPerScript)
	secondYAML, secondWant := blockScalarsYAML('q', linesPerScript)

	first, err := jyaml.Unmarshal[v1alpha1.Environment](firstYAML)
	require.NoError(t, err)
	require.Equal(t, firstWant, inlineScripts(first))

	second, err := jyaml.Unmarshal[v1alpha1.Environment](secondYAML)
	require.NoError(t, err)
	require.Equal(t, secondWant, inlineScripts(second))

	again, err := jyaml.Unmarshal[v1alpha1.Environment](firstYAML)
	require.NoError(t, err)
	assert.Equal(t, firstWant, inlineScripts(again))
	assert.Equal(t, firstWant, inlineScripts(first), "first result changed after later decodes")
	assert.Equal(t, secondWant, inlineScripts(second), "second result changed after a later decode")
}

// fuzzInputLimit bounds fuzz inputs so the fuzzer explores structure
// rather than size.
const fuzzInputLimit = 16 << 10

func FuzzUnmarshalParity(f *testing.F) {
	for _, tc := range parityInputs {
		f.Add([]byte(tc.yaml))
	}
	f.Add(templatesYAML(2, 1))
	small, _ := blockScalarsYAML('z', []int{1, 2})
	f.Add(small)

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > fuzzInputLimit {
			t.Skip("input above the fuzz size cap")
		}
		for _, strict := range []bool{false, true} {
			for _, target := range parityTargets {
				if msg := target.mismatch(data, strict); msg != "" {
					t.Fatalf("%s strict=%t: %s", target.name, strict, msg)
				}
			}
		}
	})
}

var templatePhases = []string{"pre-install", "post-runtime", "post-toolkit", "post-kubernetes", "post-install"}

const envHeaderYAML = `apiVersion: holodeck.nvidia.com/v1alpha1
kind: Environment
metadata:
  name: custom-templates
spec:
  provider: aws
  instance:
    type: g4dn.xlarge
    region: us-west-2
    os: ubuntu-22.04
  containerRuntime:
    install: true
    name: containerd
  nvidiaContainerToolkit:
    install: true
  nvidiaDriver:
    install: true
  kubernetes:
    install: true
    installer: kubeadm
    version: v1.31.1
`

// templatesYAML returns an Environment with n custom templates. Each
// template has a literal block scalar script of 2+2*steps lines, an env
// map and a timeout.
func templatesYAML(n, steps int) []byte {
	var b strings.Builder
	b.WriteString(envHeaderYAML)
	b.WriteString("  customTemplates:\n")
	for i := range n {
		fmt.Fprintf(&b, "    - name: template-%03d\n", i)
		fmt.Fprintf(&b, "      phase: %s\n", templatePhases[i%len(templatePhases)])
		fmt.Fprintf(&b, "      timeout: %d\n", 60+i)
		if i%3 == 0 {
			b.WriteString("      continueOnError: true\n")
		}
		fmt.Fprintf(&b, "      env:\n        TEMPLATE_INDEX: \"%d\"\n        LOG_LEVEL: info\n", i)
		b.WriteString("      inline: |\n")
		writeIndented(&b, templateScript(i, steps))
	}
	return []byte(b.String())
}

// templateScript is the script template i carries, as decoded.
func templateScript(i, steps int) string {
	var b strings.Builder
	b.WriteString("#!/bin/bash\nset -euo pipefail\n")
	for s := range steps {
		fmt.Fprintf(&b, "echo \"template %03d step %02d\"\napt-get install -y package-%03d-%02d\n", i, s, i, s)
	}
	return b.String()
}

// blockScalarsYAML returns an Environment whose custom templates hold
// literal block scalars of the given line counts, 64 bytes per line, and
// the scripts they decode to. Line content depends on fill, so two calls
// with different fill bytes decode to different strings.
func blockScalarsYAML(fill byte, linesPerScript []int) ([]byte, []string) {
	var b strings.Builder
	b.WriteString(envHeaderYAML)
	b.WriteString("  customTemplates:\n")
	want := make([]string, 0, len(linesPerScript))
	for i, lines := range linesPerScript {
		var script strings.Builder
		for l := range lines {
			prefix := fmt.Sprintf("%02d-%04d-", i, l)
			script.WriteString(prefix)
			script.WriteString(strings.Repeat(string(fill), 63-len(prefix)))
			script.WriteByte('\n')
		}
		want = append(want, script.String())
		fmt.Fprintf(&b, "    - name: block-%02d\n      inline: |\n", i)
		writeIndented(&b, script.String())
	}
	return []byte(b.String()), want
}

// writeIndented writes each line of text indented under a block scalar
// header at the template nesting level.
func writeIndented(b *strings.Builder, text string) {
	for _, line := range strings.SplitAfter(text, "\n") {
		if line != "" {
			b.WriteString("        ")
			b.WriteString(line)
		}
	}
}

func inlineScripts(env v1alpha1.Environment) []string {
	out := make([]string, 0, len(env.Spec.CustomTemplates))
	for _, tpl := range env.Spec.CustomTemplates {
		out = append(out, tpl.Inline)
	}
	return out
}
