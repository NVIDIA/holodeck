//go:build unix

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
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/holodeck/pkg/testutil"
)

// TestActionRefusesAWorkspaceThatIsAFIFO: a workspace that is a FIFO when
// the main phase starts, or that a step replaces with a FIFO, or with a
// link to one, after it is checked and before it is opened, makes the main
// phase fail at once, before any request, rather than wait for a writer
// to the FIFO until the job times out.
// Mutations: drop the check that the workspace is a directory -> the first
// row fails as changed while it was opened -> RED; open the workspace by
// its own name -> every row waits on the FIFO -> RED after the bound.
func TestActionRefusesAWorkspaceThatIsAFIFO(t *testing.T) {
	tests := []struct {
		name string
		// fromStart: the workspace is a FIFO before the main phase starts;
		// otherwise it is replaced just before its first open.
		fromStart bool
		// link: the workspace is replaced by a link to a FIFO beside it.
		link    bool
		wantErr string
	}{
		{name: "a FIFO from the start", fromStart: true, wantErr: "is not a directory"},
		{name: "a FIFO swapped in before the open", wantErr: "changed while it was opened"},
		{name: "a link to a FIFO swapped in before the open", link: true, wantErr: "changed while it was opened"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newActionRun(t, testutil.ValidEKSEnvironment())
			fifo := a.ws
			if tc.link {
				fifo = a.ws + "-fifo"
			}
			swap := func() error {
				if err := os.Rename(a.ws, a.ws+"-moved"); err != nil {
					return err
				}
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					return err
				}
				if tc.link {
					return os.Symlink(fifo, a.ws)
				}
				return nil
			}
			if tc.fromStart {
				require.NoError(t, swap())
			} else {
				open := a.r.openRoot
				swapped := false
				a.r.openRoot = func(name string) (*os.Root, error) {
					if !swapped {
						swapped = true
						if err := swap(); err != nil {
							return nil, err
						}
					}
					return open(name)
				}
			}

			done := make(chan error, 1)
			go func() { done <- a.create() }()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				// Let the blocked open return, so the goroutine ends.
				if f, openErr := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); openErr == nil { //nolint:gosec // G304: a path under t.TempDir()
					_ = f.Close()
				}
				t.Fatalf("the open of the workspace waited on the FIFO, then returned %v", <-done)
			}

			require.EqualError(t, err, "workspace "+a.ws+" "+tc.wantErr)
			require.Empty(t, a.f.Store.CallLog(), "requests sent")
			require.True(t, a.f.Store.Empty(), "resources left: %v", a.f.Store.ResourceCounts())
		})
	}
}
