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

package delete

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/NVIDIA/holodeck/internal/instances"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"

	cli "github.com/urfave/cli/v3"
)

type command struct {
	log       *logger.FunLogger
	cachePath string
	// eksOpts are passed to the eks provider that deletes an eks
	// environment; tests inject fake clients.
	eksOpts []eks.Option
}

// NewCommand constructs the delete command with the specified logger.
// eksOpts are passed to the eks provider that deletes an eks environment.
func NewCommand(log *logger.FunLogger, eksOpts ...eks.Option) *cli.Command {
	c := command{
		log:     log,
		eksOpts: eksOpts,
	}
	return c.build()
}

func (m command) build() *cli.Command {
	// Create the 'delete' command
	delete := cli.Command{
		Name:  "delete",
		Usage: "Delete one or more Holodeck instances",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "cachepath",
				Aliases:     []string{"c"},
				Usage:       "Path to the cache directory",
				Destination: &m.cachePath,
				Value:       filepath.Join(os.Getenv("HOME"), ".cache", "holodeck"),
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			if cmd.NArg() == 0 {
				return fmt.Errorf("at least one instance ID is required")
			}
			return m.run(cmd)
		},
	}

	return &delete
}

func (m command) run(cmd *cli.Command) error {
	manager := instances.NewManager(m.log, m.cachePath, instances.WithEKSOptions(m.eksOpts...))

	// Process each instance ID provided as an argument
	for _, instanceID := range cmd.Args().Slice() {
		// First check if the instance exists
		instance, err := manager.GetInstance(instanceID)
		if err != nil {
			return fmt.Errorf("failed to get instance %s: %w", instanceID, err)
		}

		// Delete the instance
		if err := manager.DeleteInstance(instanceID); err != nil {
			return fmt.Errorf("failed to delete instance %s: %w", instanceID, err)
		}

		m.log.Info("Successfully deleted instance %s (%s)", instanceID, instance.Name)
	}

	return nil
}
