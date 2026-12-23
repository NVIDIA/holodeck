/*
 * Copyright (c) 2023, NVIDIA CORPORATION.  All rights reserved.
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

package jyaml

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"

	"sigs.k8s.io/yaml"
)

func MarshalJSON(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func MarshalJSONIndent(v any, prefix, indent string) ([]byte, error) {
	data, err := json.MarshalIndent(v, prefix, indent)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func MarshalYAML(v any) ([]byte, error) {
	data, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func Unmarshal[T any](object any) (T, error) {
	var data []byte

	switch v := object.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	case T:
		return v, nil
	default:
		marshaled, err := yaml.Marshal(object)
		if err != nil {
			return *new(T), err
		}
		data = marshaled
	}

	return decode[T](data)
}

// decode converts YAML to JSON and decodes the JSON with json.Unmarshal,
// which reads the converted bytes in place. yaml.Unmarshal instead copies
// them into a growing json.Decoder buffer.
//
// yaml.Unmarshal converts with the target type in view: a YAML number or
// boolean bound for a string field becomes a JSON string. The untargeted
// conversion keeps it a number or boolean, which json.Unmarshal rejects for
// a string field. So a decode error, or a JSON encoding error such as for
// NaN, reruns yaml.Unmarshal and returns its result and error. An
// UnmarshalJSON or UnmarshalText method of the target then runs twice.
// Types for which the targeted conversion can change the decoded value
// rather than cause an error always use yaml.Unmarshal.
func decode[T any](data []byte) (T, error) {
	if needsTargetedConversion(reflect.TypeFor[T]()) {
		return decodeStreaming[T](data)
	}

	jsonBytes, err := yaml.YAMLToJSON(data)
	if err != nil {
		if isJSONEncodeError(err) {
			return decodeStreaming[T](data)
		}
		// YAML syntax and map key errors do not depend on the target type.
		// Wrap them as yaml.Unmarshal does.
		return *new(T), fmt.Errorf("error converting YAML to JSON: %w", err)
	}

	var result T
	if err := json.Unmarshal(jsonBytes, &result); err != nil {
		return decodeStreaming[T](data)
	}
	return result, nil
}

// decodeStreaming decodes data with yaml.Unmarshal.
func decodeStreaming[T any](data []byte) (T, error) {
	var result T
	if err := yaml.Unmarshal(data, &result); err != nil {
		return *new(T), err
	}
	return result, nil
}

func isJSONEncodeError(err error) bool {
	var valueErr *json.UnsupportedValueError
	var typeErr *json.UnsupportedTypeError
	var marshalerErr *json.MarshalerError
	return errors.As(err, &valueErr) || errors.As(err, &typeErr) || errors.As(err, &marshalerErr)
}

var (
	jsonNumberType      = reflect.TypeFor[json.Number]()
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
)

// targetedTypes caches needsTargetedConversion by type, as encoding/json
// caches its per-type field lists.
var targetedTypes sync.Map // map[reflect.Type]bool

// needsTargetedConversion reports whether, for some YAML input,
// yaml.Unmarshal and json.Unmarshal of the untargeted conversion can both
// succeed with different values of type t. The targeted conversion
// resolves keys to fields with a copy of an older encoding/json, and turns
// a YAML number or boolean into a JSON string wherever that copy finds a
// string. Where the copy and json.Unmarshal resolve a value alike,
// json.Unmarshal rejects the unconverted number or boolean, and decode
// falls back to yaml.Unmarshal.
func needsTargetedConversion(t reflect.Type) bool {
	if needs, ok := targetedTypes.Load(t); ok {
		return needs.(bool)
	}
	// yaml.Unmarshal decodes into an interface that holds a pointer to the
	// result. For a null document it sets that interface to nil, where
	// json.Unmarshal calls UnmarshalJSON with null. conversionDiffers
	// covers UnmarshalJSONFrom. Otherwise yaml.Unmarshal converts with the
	// pointer to the result in view.
	needs := reflect.PointerTo(t).Implements(jsonUnmarshalerType) ||
		conversionDiffers(reflect.PointerTo(t), true, map[visit]bool{})
	targetedTypes.Store(t, needs)
	return needs
}

// visit is a type at a position that has an address or not.
type visit struct {
	t           reflect.Type
	addressable bool
}

// conversionDiffers reports whether the targeted conversion can change
// what json.Unmarshal decodes into a value of type t. addressable tells
// whether the conversion sees the value at an address, which it needs to
// find a pointer method.
func conversionDiffers(t reflect.Type, addressable bool, seen map[visit]bool) bool {
	if t == jsonNumberType {
		// json.Number accepts the JSON string the conversion makes of a
		// number, which has float32 precision. This holds without json/v2
		// too, where json.Number has no UnmarshalJSONFrom.
		return true
	}
	v := visit{t, addressable}
	if seen[v] {
		return false
	}
	seen[v] = true

	if t.Kind() == reflect.Pointer {
		if t.Implements(jsonUnmarshalerType) {
			// Both pass the unconverted value to UnmarshalJSON.
			return false
		}
		// The conversion allocates the value the pointer points to and
		// looks for its pointer methods through t. A named pointer type
		// has no methods, so behind one it finds none.
		return conversionDiffers(t.Elem(), t.Name() == "", seen)
	}
	if hasUnmarshalJSONFrom(reflect.PointerTo(t)) {
		// json.Unmarshal calls UnmarshalJSONFrom, also for a null document.
		// The conversion does not look for it, so it converts what the
		// method receives.
		return true
	}
	if reflect.PointerTo(t).Implements(jsonUnmarshalerType) {
		// json.Unmarshal finds UnmarshalJSON on any value it decodes into.
		// The conversion finds it only at the address of a value of a
		// named type; elsewhere it converts what UnmarshalJSON receives.
		return !addressable || t.Name() == ""
	}
	switch t.Kind() {
	case reflect.Slice:
		// The conversion targets a new element, which has an address.
		return conversionDiffers(t.Elem(), true, seen)
	case reflect.Map:
		// The conversion targets the zero value of the element type, which
		// has no address. Both turn YAML keys into the same JSON strings.
		return conversionDiffers(t.Elem(), false, seen)
	case reflect.Struct:
		return structConversionDiffers(t, addressable, seen)
	default:
		// The conversion leaves array elements and interface values
		// untargeted.
		return false
	}
}

// structConversionDiffers reports whether the conversion and
// json.Unmarshal can resolve a key to different fields of struct type t,
// or resolve it alike to a field for which conversionDiffers.
func structConversionDiffers(t reflect.Type, addressable bool, seen map[visit]bool) bool {
	var names []string
	if fieldsDiffer(t, addressable, false, &names, seen, map[reflect.Type]bool{t: true}) {
		return true
	}
	// For a key that matches no name exactly, the conversion takes the
	// first name in field order that matches regardless of case.
	// json.Unmarshal takes the shallowest one.
	for i, a := range names {
		for _, b := range names[i+1:] {
			if a != b && strings.EqualFold(a, b) {
				return true
			}
		}
	}
	return false
}

// fieldsDiffer checks the fields of struct type t and of the structs it
// embeds, and appends their JSON names to names. promoted tells whether t
// is itself embedded.
func fieldsDiffer(t reflect.Type, addressable, promoted bool, names *[]string, seen map[visit]bool, embedded map[reflect.Type]bool) bool {
	for sf := range t.Fields() {
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		ft := sf.Type
		if ft.Name() == "" && ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if !sf.IsExported() {
			if sf.Anonymous && ft.Kind() == reflect.Struct {
				// The conversion skips an embedded struct of an unexported
				// type. json.Unmarshal decodes into its exported fields.
				return true
			}
			continue
		}

		name, opts, _ := strings.Cut(tag, ",")
		if sf.Anonymous && name == "" && ft.Kind() == reflect.Struct {
			if !embedded[ft] {
				embedded[ft] = true
				if fieldsDiffer(ft, addressable, true, names, seen, embedded) {
					return true
				}
			}
			continue
		}
		if !portableOptions(opts) {
			return true
		}
		if name == "" {
			name = sf.Name
		}
		if !portableName(name) {
			return true
		}
		*names = append(*names, name)

		if promoted {
			// For a promoted field, the conversion targets the embedded
			// struct, so it converts a mapping against the fields of that
			// struct rather than of the field.
			if acceptsObject(sf.Type) {
				return true
			}
			continue
		}
		if conversionDiffers(sf.Type, addressable, seen) {
			return true
		}
	}
	return false
}

// portableOptions reports whether every option in a comma-separated tag
// option list leaves field resolution and decoding to json.Unmarshal as
// the conversion expects. json.Unmarshal also reads embed, case and
// format, which the conversion ignores.
//
// Rejecting case:ignore and format: is a precaution that no test can pin
// with the current encoding/json. In its v1 mode, case:ignore matches
// names as a field without the option does, and a format: option makes
// json.Unmarshal reject any object for the struct, so decode falls back
// to yaml.Unmarshal. Without json/v2, both options are ignored.
func portableOptions(opts string) bool {
	for opt := range strings.SplitSeq(opts, ",") {
		switch opt {
		case "", "omitempty", "omitzero", "string", "inline":
		default:
			return false
		}
	}
	return true
}

// namePunctuation is the punctuation the conversion accepts in a JSON
// name.
const namePunctuation = "!#$%&()*+-./:<=>?@[]^_{|}~ "

// portableName reports whether the conversion and json.Unmarshal read
// the JSON name s alike: it holds only ASCII letters, digits and
// namePunctuation. For any other tag name the conversion uses the Go
// field name, while json.Unmarshal accepts most such names.
func portableName(s string) bool {
	for i := range len(s) {
		c := s[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') ||
			strings.IndexByte(namePunctuation, c) >= 0 {
			continue
		}
		return false
	}
	return true
}

// acceptsObject reports whether json.Unmarshal can decode a JSON object
// into a value of type t.
func acceptsObject(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct, reflect.Map, reflect.Interface:
		return true
	default:
		pt := reflect.PointerTo(t)
		return pt.Implements(jsonUnmarshalerType) || hasUnmarshalJSONFrom(pt)
	}
}

// hasUnmarshalJSONFrom reports whether type t has a method named
// UnmarshalJSONFrom. With json/v2 behind encoding/json, json.Unmarshal
// calls it ahead of UnmarshalJSON. Checking the name rather than the
// json/v2 interface keeps this file free of go1.27 API.
func hasUnmarshalJSONFrom(t reflect.Type) bool {
	_, ok := t.MethodByName("UnmarshalJSONFrom")
	return ok
}

func UnmarshalStrict[T any](object any) (T, error) {
	var data []byte

	switch v := object.(type) {
	case string:
		data = []byte(v)
	case []byte:
		data = v
	case T:
		return v, nil
	default:
		marshaled, err := yaml.Marshal(object)
		if err != nil {
			return *new(T), err
		}
		data = marshaled
	}

	var result T
	if err := yaml.UnmarshalStrict(data, &result); err != nil {
		return *new(T), err
	}

	return result, nil
}

func UnmarshalFromFile[T any](filename string) (T, error) {
	data, err := os.ReadFile(filename) // nolint:gosec
	if err != nil {
		return *new(T), fmt.Errorf("error reading file: %w", err)
	}
	return Unmarshal[T](data)
}
