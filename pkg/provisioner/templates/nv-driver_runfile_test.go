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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func runfileEnv(url, checksum string) v1alpha1.Environment {
	return v1alpha1.Environment{Spec: v1alpha1.EnvironmentSpec{
		NVIDIADriver: v1alpha1.NVIDIADriver{
			Install: true,
			Source:  v1alpha1.DriverSourceRunfile,
			Runfile: &v1alpha1.DriverRunfileSpec{URL: url, Checksum: checksum},
		},
	}}
}

func TestNewNvDriver_RunfileRequiresHTTPSAndSHA256(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		checksum string
		wantErr  string
	}{
		{
			name:    "missing checksum",
			url:     "https://download.nvidia.com/driver.run",
			wantErr: "nvidia driver: driver runfile source requires 'checksum' (sha256:<64 hex digits>)",
		},
		{
			name:     "malformed checksum",
			url:      "https://download.nvidia.com/driver.run",
			checksum: "sha256:abc123",
			wantErr:  `nvidia driver: driver runfile checksum "sha256:abc123" is not sha256:<64 hex digits>`,
		},
		{
			name:     "plain HTTP URL",
			url:      "http://download.nvidia.com/driver.run",
			checksum: "sha256:" + emptySHA256,
			wantErr:  `nvidia driver: driver runfile url "http://download.nvidia.com/driver.run" must be an https URL with a host`,
		},
		{
			name:     "URL that breaks out of the shell string",
			url:      `https://download.nvidia.com/driver.run"; touch /tmp/x; "`,
			checksum: "sha256:" + emptySHA256,
			wantErr:  `nvidia driver: driver runfile url "https://download.nvidia.com/driver.run\"; touch /tmp/x; \"" contains a quote, backslash, dollar sign, backquote or whitespace`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewNvDriver(runfileEnv(tc.url, tc.checksum))
			require.Error(t, err)
			assert.Equal(t, tc.wantErr, err.Error())
		})
	}
}

func TestNvDriver_RunfileTemplateVerifiesBeforeInstall(t *testing.T) {
	env := runfileEnv("https://download.nvidia.com/driver.run", "sha256:"+emptySHA256)
	nvd, err := NewNvDriver(env)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, nvd.Execute(&buf, env))
	out := buf.String()

	assert.NotContains(t, out, "wget")
	assert.NotContains(t, out, `if [[ -n "${RUNFILE_CHECKSUM}" ]]`)
	assert.Contains(t, out, `RUNFILE_CHECKSUM="sha256:`+emptySHA256+`"`)

	download := `holodeck_download_verified "${RUNFILE_URL}" "${RUNFILE_CHECKSUM}" "${WORK_DIR}/driver.run"`
	run := `sudo "${WORK_DIR}/driver.run" --silent --dkms`
	require.Contains(t, out, download)
	require.Contains(t, out, run)
	assert.Less(t, strings.Index(out, download), strings.Index(out, run))
}
