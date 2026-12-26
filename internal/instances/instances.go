/*
 * Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

package instances

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/logger"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provider/eks"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// InstanceLabelKey is the key used to label AWS instances
	InstanceLabelKey = "holodeck-instance-id"
	// InstanceProvisionedLabelKey is the key used to label AWS instances with their provisioning status
	InstanceProvisionedLabelKey = "holodeck-instance-provisioned"
)

// instanceIDPattern matches valid 8-character hex instance IDs
var instanceIDPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

// uuidPattern matches valid UUID-format instance IDs (backward compatibility)
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Instance represents a running Holodeck instance
type Instance struct {
	ID          string
	Name        string
	Provider    v1alpha1.Provider
	CreatedAt   time.Time
	Status      string
	CacheFile   string
	Provisioned bool

	// Cluster information (nil for single-node)
	IsCluster   bool
	ClusterInfo *ClusterInfo
}

// ClusterInfo holds summary information about a multinode cluster
type ClusterInfo struct {
	Region               string
	ControlPlaneCount    int32
	WorkerCount          int32
	TotalNodes           int32
	ReadyNodes           int32
	ControlPlaneEndpoint string
	HAEnabled            bool
}

// Manager handles instance operations
type Manager struct {
	log       *logger.FunLogger
	cachePath string
	// eksOpts are passed to every eks provider the manager builds.
	eksOpts []eks.Option
}

// ManagerOption configures a Manager.
type ManagerOption func(*Manager)

// WithEKSOptions passes opts to every eks provider the manager builds; tests
// inject fake clients with it.
func WithEKSOptions(opts ...eks.Option) ManagerOption {
	return func(m *Manager) { m.eksOpts = append(m.eksOpts, opts...) }
}

// NewManager creates a new instance manager
func NewManager(log *logger.FunLogger, cachePath string, opts ...ManagerOption) *Manager {
	if cachePath == "" {
		cachePath = filepath.Join(os.Getenv("HOME"), ".cache", "holodeck")
	}
	m := &Manager{
		log:       log,
		cachePath: cachePath,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// GenerateInstanceID creates a unique ID for a new instance
func (m *Manager) GenerateInstanceID() (string, error) {
	b := make([]byte, 4) // 4 bytes = 8 hex characters
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate instance ID: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// EKSClusterName returns the cluster name of the eks environment whose cache
// records st and whose instance ID is instanceID: st.ClusterName, or, when
// the cache records no cluster (create failed before the cluster step), the
// instance ID that create names the cluster after. Commands that build the
// eks provider for an existing environment pass it, so the provider checks
// the IAM role names create used, not names derived from metadata.name.
func EKSClusterName(st *v1alpha1.EKSStatus, instanceID string) string {
	if st != nil && st.ClusterName != "" {
		return st.ClusterName
	}
	return instanceID
}

// GetInstanceCacheFile returns the cache file path for an instance.
// It validates that the instance ID matches expected formats to prevent path traversal.
func (m *Manager) GetInstanceCacheFile(instanceID string) (string, error) {
	if !instanceIDPattern.MatchString(instanceID) && !uuidPattern.MatchString(instanceID) {
		return "", fmt.Errorf("invalid instance ID format: %q", instanceID)
	}
	return filepath.Join(m.cachePath, instanceID+".yaml"), nil
}

// getProviderStatus retrieves the status of the instance instanceID, whose
// environment is env and whose cache is cacheFile, from its provider. For
// eks, env is the cache as the caller decoded it, and the status comes from
// its conditions: the provider's Status would read and decode cacheFile
// again. eks.New still checks env, and it loads no AWS config, so list and
// status need no credentials.
func (m *Manager) getProviderStatus(env v1alpha1.Environment, cacheFile, instanceID string) string {
	status := "unknown"
	switch env.Spec.Provider {
	case v1alpha1.ProviderAWS:
		client, err := aws.New(m.log, env, cacheFile)
		if err != nil {
			m.log.Warning("Failed to create AWS provider for status check: %v", err)
			return status
		}
		conditions, err := client.Status()
		if err != nil {
			m.log.Warning("Failed to get instance status: %v", err)
			return status
		}
		return statusFromConditions(conditions)
	case v1alpha1.ProviderEKS:
		// A cache the provider rejects (no spec.eks, or an IAM role name
		// over the limit) has no status.
		if _, err := eks.New(m.log, env, cacheFile, append([]eks.Option{
			eks.WithClusterName(EKSClusterName(env.Status.EKS, instanceID)),
		}, m.eksOpts...)...); err != nil {
			m.log.Warning("Failed to create EKS provider for status check: %v", err)
			return status
		}
		return statusFromConditions(env.Status.Conditions)
	}
	return status
}

// statusFromConditions maps the conditions of a provider's Status to the
// status that list and status print: the first True condition among them
// gives "terminated", "degraded" or "degraded (<reason>)", "progressing" or
// "running"; with none it is "unknown".
func statusFromConditions(conditions []metav1.Condition) string {
	for _, condition := range conditions {
		if condition.Status != metav1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case v1alpha1.ConditionTerminated:
			return "terminated"
		case v1alpha1.ConditionDegraded:
			if condition.Reason != "" {
				return fmt.Sprintf("degraded (%s)", condition.Reason)
			}
			return "degraded"
		case v1alpha1.ConditionProgressing:
			return "progressing"
		case v1alpha1.ConditionAvailable:
			return "running"
		}
	}
	return "unknown"
}

// ListInstances returns all running instances
func (m *Manager) ListInstances() ([]Instance, error) {
	var instances []Instance

	// Read all cache files
	files, err := os.ReadDir(m.cachePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read cache directory: %w", err)
	}

	for _, file := range files {
		if filepath.Ext(file.Name()) != ".yaml" {
			continue
		}

		instanceID := file.Name()[:len(file.Name())-5] // Remove .yaml extension
		cacheFile := filepath.Join(m.cachePath, file.Name())

		env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](cacheFile)
		if err != nil {
			m.log.Warning("Failed to read cache file %s: %v", cacheFile, err)
			continue
		}

		// Get instance status from provider
		status := m.getProviderStatus(env, cacheFile, instanceID)

		// Get file info for creation time
		fileInfo, err := os.Stat(cacheFile)
		if err != nil {
			m.log.Warning("Failed to get file info for %s: %v", cacheFile, err)
			continue
		}

		// For old cache files, use the filename as the ID
		// This ensures backward compatibility with existing cache files
		if env.Labels == nil || env.Labels[InstanceLabelKey] == "" {
			// Try to use the filename as the ID if it looks like a UUID
			if len(instanceID) == 36 { // UUID length
				env.Labels = make(map[string]string)
				env.Labels[InstanceLabelKey] = instanceID
			} else {
				// Skip files that don't have an instance ID and aren't UUIDs
				continue
			}
		}

		instance := Instance{
			ID:          env.Labels[InstanceLabelKey],
			Name:        env.Name,
			Provider:    env.Spec.Provider,
			CreatedAt:   fileInfo.ModTime(),
			Status:      status,
			CacheFile:   cacheFile,
			Provisioned: env.Labels[InstanceProvisionedLabelKey] == "true",
			IsCluster:   env.Spec.Cluster != nil,
		}

		// Add cluster info if available
		if env.Spec.Cluster != nil {
			instance.ClusterInfo = &ClusterInfo{
				Region:            env.Spec.Cluster.Region,
				ControlPlaneCount: env.Spec.Cluster.ControlPlane.Count,
			}
			if env.Spec.Cluster.Workers != nil {
				instance.ClusterInfo.WorkerCount = env.Spec.Cluster.Workers.Count
			}
			if env.Spec.Cluster.HighAvailability != nil {
				instance.ClusterInfo.HAEnabled = env.Spec.Cluster.HighAvailability.Enabled
			}
			if env.Status.Cluster != nil {
				instance.ClusterInfo.TotalNodes = env.Status.Cluster.TotalNodes
				instance.ClusterInfo.ReadyNodes = env.Status.Cluster.ReadyNodes
				instance.ClusterInfo.ControlPlaneEndpoint = env.Status.Cluster.ControlPlaneEndpoint
			}
		}

		instances = append(instances, instance)
	}

	return instances, nil
}

// GetInstance returns details for a specific instance
func (m *Manager) GetInstance(instanceID string) (*Instance, error) {
	cacheFile, err := m.GetInstanceCacheFile(instanceID)
	if err != nil {
		return nil, fmt.Errorf("invalid instance ID: %w", err)
	}

	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](cacheFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read cache file: %w", err)
	}

	fileInfo, err := os.Stat(cacheFile)
	if err != nil {
		return nil, fmt.Errorf("failed to get file info: %w", err)
	}

	// Get instance status from provider
	status := m.getProviderStatus(env, cacheFile, instanceID)

	instance := &Instance{
		ID:          instanceID,
		Name:        env.Name,
		Provider:    env.Spec.Provider,
		CreatedAt:   fileInfo.ModTime(),
		Status:      status,
		CacheFile:   cacheFile,
		Provisioned: env.Labels[InstanceProvisionedLabelKey] == "true",
		IsCluster:   env.Spec.Cluster != nil,
	}

	// Add cluster info if available
	if env.Spec.Cluster != nil {
		instance.ClusterInfo = &ClusterInfo{
			Region:            env.Spec.Cluster.Region,
			ControlPlaneCount: env.Spec.Cluster.ControlPlane.Count,
		}
		if env.Spec.Cluster.Workers != nil {
			instance.ClusterInfo.WorkerCount = env.Spec.Cluster.Workers.Count
		}
		if env.Spec.Cluster.HighAvailability != nil {
			instance.ClusterInfo.HAEnabled = env.Spec.Cluster.HighAvailability.Enabled
		}
		if env.Status.Cluster != nil {
			instance.ClusterInfo.TotalNodes = env.Status.Cluster.TotalNodes
			instance.ClusterInfo.ReadyNodes = env.Status.Cluster.ReadyNodes
			instance.ClusterInfo.ControlPlaneEndpoint = env.Status.Cluster.ControlPlaneEndpoint
		}
	}

	return instance, nil
}

// DeleteInstance removes an instance
func (m *Manager) DeleteInstance(instanceID string) error {
	cacheFile, err := m.GetInstanceCacheFile(instanceID)
	if err != nil {
		return fmt.Errorf("invalid instance ID: %w", err)
	}

	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](cacheFile)
	if err != nil {
		return fmt.Errorf("failed to read cache file: %w", err)
	}

	// Delete resources based on provider
	switch env.Spec.Provider {
	case v1alpha1.ProviderAWS:
		client, err := aws.New(m.log, env, cacheFile)
		if err != nil {
			return fmt.Errorf("failed to create AWS provider: %w", err)
		}
		if err := client.Delete(); err != nil {
			return fmt.Errorf("failed to delete AWS resources: %w", err)
		}
	case v1alpha1.ProviderEKS:
		client, err := eks.New(m.log, env, cacheFile, append([]eks.Option{
			eks.WithClusterName(EKSClusterName(env.Status.EKS, instanceID)),
		}, m.eksOpts...)...)
		if err != nil {
			return fmt.Errorf("failed to create EKS provider: %w", err)
		}
		if err := client.Delete(); err != nil {
			return fmt.Errorf("failed to delete EKS resources: %w", err)
		}
	case v1alpha1.ProviderSSH:
		m.log.Info("SSH infrastructure cleanup not implemented")
	}

	// Remove cache file
	if err := os.Remove(cacheFile); err != nil {
		return fmt.Errorf("failed to remove cache file: %w", err)
	}

	return nil
}

// GetInstanceByFilename returns details for a specific instance by its filename
func (m *Manager) GetInstanceByFilename(filename string) (*Instance, error) {
	cacheFile, err := m.GetInstanceCacheFile(filename)
	if err != nil {
		return nil, fmt.Errorf("invalid instance ID: %w", err)
	}

	env, err := jyaml.UnmarshalFromFile[v1alpha1.Environment](cacheFile)
	if err != nil {
		return nil, fmt.Errorf("failed to read cache file: %w", err)
	}

	fileInfo, err := os.Stat(cacheFile)
	if err != nil {
		return nil, fmt.Errorf("failed to get file info: %w", err)
	}

	// Get instance status from provider
	status := m.getProviderStatus(env, cacheFile, filename)

	return &Instance{
		ID:        filename,
		Name:      env.Name,
		Provider:  env.Spec.Provider,
		CreatedAt: fileInfo.ModTime(),
		Status:    status,
		CacheFile: cacheFile,
	}, nil
}
