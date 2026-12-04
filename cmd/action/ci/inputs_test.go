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

package ci

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadAWSCredentialInputs(t *testing.T) {
	//nolint:gosec // G101: fake credentials, never sent anywhere
	const (
		inKey     = "AKIAHOLODECKFAKEINPT"
		inSecret  = "holodeck-fake-input-secret"
		inToken   = "holodeck-fake-input-token"
		envKey    = "AKIAHOLODECKFAKEENV1"
		envSecret = "holodeck-fake-env-secret"
		envToken  = "holodeck-fake-env-token"
	)

	// unset marks a variable that must be absent from the environment.
	const unset = "\x00unset"

	tests := []struct {
		name    string
		inputs  map[string]string
		env     map[string]string
		want    map[string]string
		wantErr bool
	}{
		{
			name:   "static keys",
			inputs: map[string]string{"INPUT_AWS_ACCESS_KEY_ID": inKey, "INPUT_AWS_SECRET_ACCESS_KEY": inSecret},
			want:   map[string]string{"AWS_ACCESS_KEY_ID": inKey, "AWS_SECRET_ACCESS_KEY": inSecret, "AWS_SESSION_TOKEN": unset},
		},
		{
			name: "temporary credentials of an assumed role",
			inputs: map[string]string{
				"INPUT_AWS_ACCESS_KEY_ID": inKey, "INPUT_AWS_SECRET_ACCESS_KEY": inSecret,
				"INPUT_AWS_SESSION_TOKEN": inToken,
			},
			want: map[string]string{"AWS_ACCESS_KEY_ID": inKey, "AWS_SECRET_ACCESS_KEY": inSecret, "AWS_SESSION_TOKEN": inToken},
		},
		{
			name: "input token replaces an environment token",
			inputs: map[string]string{
				"INPUT_AWS_ACCESS_KEY_ID": inKey, "INPUT_AWS_SECRET_ACCESS_KEY": inSecret,
				"INPUT_AWS_SESSION_TOKEN": inToken,
			},
			env:  map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret, "AWS_SESSION_TOKEN": envToken},
			want: map[string]string{"AWS_ACCESS_KEY_ID": inKey, "AWS_SECRET_ACCESS_KEY": inSecret, "AWS_SESSION_TOKEN": inToken},
		},
		{
			name:   "static key inputs drop a stale environment token",
			inputs: map[string]string{"INPUT_AWS_ACCESS_KEY_ID": inKey, "INPUT_AWS_SECRET_ACCESS_KEY": inSecret},
			env:    map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret, "AWS_SESSION_TOKEN": envToken},
			want:   map[string]string{"AWS_ACCESS_KEY_ID": inKey, "AWS_SECRET_ACCESS_KEY": inSecret, "AWS_SESSION_TOKEN": unset},
		},
		{
			name: "no inputs keep credentials from the environment",
			env:  map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret, "AWS_SESSION_TOKEN": envToken},
			want: map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret, "AWS_SESSION_TOKEN": envToken},
		},
		{
			name:    "session token without an access key",
			inputs:  map[string]string{"INPUT_AWS_SESSION_TOKEN": inToken},
			env:     map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret},
			want:    map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret, "AWS_SESSION_TOKEN": unset},
			wantErr: true,
		},
		{
			name:    "key and session token without a secret key",
			inputs:  map[string]string{"INPUT_AWS_ACCESS_KEY_ID": inKey, "INPUT_AWS_SESSION_TOKEN": inToken},
			env:     map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret},
			want:    map[string]string{"AWS_ACCESS_KEY_ID": envKey, "AWS_SECRET_ACCESS_KEY": envSecret, "AWS_SESSION_TOKEN": unset},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{
				"INPUT_AWS_ACCESS_KEY_ID", "INPUT_AWS_SECRET_ACCESS_KEY", "INPUT_AWS_SESSION_TOKEN",
				"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
			} {
				// t.Setenv restores the variable after the test; Unsetenv
				// then makes it absent, not empty, for this test.
				t.Setenv(k, "")
				require.NoError(t, os.Unsetenv(k))
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			for k, v := range tc.inputs {
				t.Setenv(k, v)
			}

			err := readAWSCredentialInputs()
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			for k, want := range tc.want {
				got, ok := os.LookupEnv(k)
				if want == unset {
					assert.False(t, ok, "%s should be unset, got %q", k, got)
					continue
				}
				assert.True(t, ok, "%s should be set", k)
				assert.Equal(t, want, got, k)
			}
		})
	}
}
