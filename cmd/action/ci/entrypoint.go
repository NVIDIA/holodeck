/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
	"github.com/NVIDIA/holodeck/internal/checkpoint"
	"github.com/NVIDIA/holodeck/pkg/jyaml"
	"github.com/NVIDIA/holodeck/pkg/provider/aws"
	"github.com/NVIDIA/holodeck/pkg/provisioner"
	"github.com/NVIDIA/holodeck/pkg/utils"
)

// create runs the main phase. It reads the environment INPUT_HOLODECK_CONFIG
// names in the workspace, checks it, drops any status it carries and draws
// its name. Before any cloud write it creates a checkpoint under stateBase,
// bound to this run, this invocation, the environment's provider, name and
// region, and the caller's account, and saves the checkpoint's handle to
// GITHUB_STATE for the post phase. The provider keeps its cache in the
// checkpoint. When anything fails after that, create deletes what the
// checkpoint records.
func (r *runner) create() error {
	r.log.Info("Running the main phase")

	if err := readInputs(); err != nil {
		return err
	}
	stateFile := os.Getenv("GITHUB_STATE")
	if stateFile == "" {
		return errors.New("GITHUB_STATE is not set")
	}

	cfg, configFile, err := r.readConfig()
	if err != nil {
		return err
	}

	// Reject an environment that breaks a rule needing no cloud call (the
	// spec.eks rules among them) before creating anything.
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid environment in %s: %w", configFile, err)
	}

	// Reject a malformed sshConfig up front, before creating any cloud resources.
	if err := cfg.Spec.SSHConfig.Validate(); err != nil {
		return fmt.Errorf("invalid sshConfig in %s: %w", configFile, err)
	}

	// Cluster-mode sshConfig semantics (bastion, agent, per-node host-key
	// policy) are undesigned (#851); reject rather than silently ignore.
	if err := cfg.Spec.ValidateSSHConfigMode(); err != nil {
		return err
	}

	// The status is the providers' record of what they created; one in the
	// input would make the delete act on resources this run never created.
	if !reflect.DeepEqual(cfg.Status, v1alpha1.EnvironmentStatus{}) {
		r.log.Warning("Ignoring the status in %s", configFile)
		cfg.Status = v1alpha1.EnvironmentStatus{}
	}

	// If no containerruntime is specified, default to none
	if cfg.Spec.ContainerRuntime.Name == "" {
		cfg.Spec.ContainerRuntime.Name = v1alpha1.ContainerRuntimeNone
	}

	// Set default values for the environment
	setCfgName(&cfg)

	var key []byte
	if cfg.Spec.Provider == v1alpha1.ProviderAWS {
		if key, err = r.readSSHKey(); err != nil {
			return err
		}
	}

	b, err := checkpoint.RunFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	b.Provider = string(cfg.Spec.Provider)
	b.Name = cfg.Name
	b.Region = environmentRegion(&cfg)
	if b.Account, err = r.account(b.Region); err != nil {
		return err
	}
	if b.Invocation, err = checkpoint.NewHandle(); err != nil {
		return err
	}
	cp, err := checkpoint.NewStore(r.stateBase).Create(b)
	if err != nil {
		return fmt.Errorf("create checkpoint: %w", err)
	}
	defer cp.Close() //nolint:errcheck // Remove may have closed it

	if err := saveState(stateFile, stateKey, b.Invocation); err != nil {
		return errors.Join(fmt.Errorf("save the checkpoint handle to GITHUB_STATE: %w", err), r.deleteRecorded(cp, b))
	}
	if err := r.createRecorded(cp, &cfg, key); err != nil {
		r.log.Error(err)
		return errors.Join(err, r.deleteRecorded(cp, b))
	}
	return nil
}

// createRecorded creates cfg with the provider's cache in the checkpoint
// cp, copies the record to the workspace for later steps, and finishes the
// environment: for aws it stages key in cp and provisions the host. The
// provider for eks, and the provisioner for aws when cfg installs
// Kubernetes, write the kubeconfig to cp, and createRecorded installs it in
// the workspace. It removes the staged key before it returns, whether it
// succeeds or not: only the provisioner reads it.
func (r *runner) createRecorded(cp *checkpoint.Checkpoint, cfg *v1alpha1.Environment, key []byte) error {
	var keyFile string
	if cfg.Spec.Provider == v1alpha1.ProviderAWS {
		defer r.removeStagedKey(cp)
		if err := cp.WriteFile(sshKeyFile, key); err != nil {
			return fmt.Errorf("stage ssh key: %w", err)
		}
		keyFile = cp.Path(sshKeyFile)
	}

	provider, err := r.newProvider(cfg, cp)
	if err != nil {
		return fmt.Errorf("failed to create provider: %w", err)
	}
	if err := provider.Create(); err != nil {
		return err
	}

	data, err := cp.ReadFile(checkpoint.EnvironmentFile)
	if err != nil {
		return fmt.Errorf("read checkpointed environment: %w", err)
	}
	r.exportCache(data)

	// The nodes of an eks environment take no SSH, and Create wrote the
	// kubeconfig, so there is nothing to provision.
	if cfg.Spec.Provider == v1alpha1.ProviderEKS {
		return r.installKubeconfig(cp)
	}

	recorded, err := jyaml.Unmarshal[v1alpha1.Environment](data)
	if err != nil {
		return fmt.Errorf("read checkpointed environment: %w", err)
	}
	var hostURL string
	for _, p := range recorded.Status.Properties {
		if p.Name == aws.PublicDnsName {
			hostURL = p.Value
			break
		}
	}
	cfg.Spec.PrivateKey = keyFile
	cfg.Spec.Username = "ubuntu"
	if err := r.provision(cfg, hostURL, keyFile, cp.Path(kubeconfigFile)); err != nil {
		return err
	}
	if !cfg.Spec.Kubernetes.Install {
		return nil
	}
	return r.installKubeconfig(cp)
}

// removeStagedKey removes the SSH key the main phase stages in cp for the
// provisioner. No delete reads it: the providers delete through the AWS
// API. A failure is logged, and the post phase tries again.
func (r *runner) removeStagedKey(cp *checkpoint.Checkpoint) {
	if err := cp.RemoveFile(sshKeyFile); err != nil {
		r.log.Warning("Could not remove the staged SSH key: %v", err)
	}
}

// provisionHost runs the provisioner on hostURL and, when cfg installs
// Kubernetes, writes the kubeconfig to the file kubeconfig. That file is in
// the checkpoint and stays the Action user's; installKubeconfig gives the
// copy in the workspace to the workspace's owner.
func (r *runner) provisionHost(cfg *v1alpha1.Environment, hostURL, keyFile, kubeconfig string) error {
	p, err := provisioner.New(r.log, keyFile, cfg.Spec.Username, hostURL,
		provisioner.WithSSHConfig(cfg.Spec.SSHConfig))
	if err != nil {
		return err
	}
	defer p.Client.Close() // nolint: errcheck

	r.log.Info("Provisioning ⚙")
	if _, err = p.Run(*cfg); err != nil {
		return fmt.Errorf("failed to run provisioner: %w", err)
	}

	if cfg.Spec.Kubernetes.Install {
		// GetKubeConfig sets a remote-access server before it writes the
		// file.
		err = utils.GetKubeConfig(r.log, cfg, hostURL, kubeconfig)
		if err != nil {
			return fmt.Errorf("failed to get kubeconfig: %w", err)
		}
	}

	return nil
}

// readConfig reads the environment file INPUT_HOLODECK_CONFIG names. The
// name must be a local path, and the file a regular file that stays inside
// the workspace when every symbolic link on the way is followed. The
// workspace itself must be a directory, not a link, as openWorkspace
// checks: this is the main phase's first use of it, before any request.
// It returns the environment and the file's path for messages.
func (r *runner) readConfig() (v1alpha1.Environment, string, error) {
	var cfg v1alpha1.Environment
	name := os.Getenv("INPUT_HOLODECK_CONFIG")
	if name == "" {
		return cfg, "", errors.New("config file not provided")
	}
	if !filepath.IsLocal(name) {
		return cfg, "", fmt.Errorf("config file %q is not a path inside the workspace", name)
	}
	ws, _, err := r.openWorkspace()
	if err != nil {
		return cfg, "", err
	}
	defer ws.Close() //nolint:errcheck // read-only
	data, err := readWorkspaceFile(ws, name)
	if err != nil {
		return cfg, "", fmt.Errorf("read config file %s: %w", name, err)
	}
	cfg, err = jyaml.Unmarshal[v1alpha1.Environment](data)
	if err != nil {
		return cfg, "", fmt.Errorf("error reading config file: %w", err)
	}
	return cfg, filepath.Join(r.workspace, name), nil
}

// readWorkspaceFile reads the regular file name in the workspace ws, so
// that neither ".." nor a symbolic link leads it out of ws. A FIFO is
// opened without blocking and refused.
func readWorkspaceFile(ws *os.Root, name string) ([]byte, error) {
	f, err := ws.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return io.ReadAll(f)
}

// readSSHKey returns the SSH private key of an aws environment: the content
// of <ws>/holodeck_ssh_key, which must be a regular file in the workspace
// itself and is removed from it, or else AWS_SSH_KEY.
func (r *runner) readSSHKey() ([]byte, error) {
	root, _, err := r.openWorkspace()
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // closes the directory handle

	checked, err := root.Lstat(holodeckSSHKey)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		key := os.Getenv("AWS_SSH_KEY")
		if key == "" {
			return nil, errors.New("ssh key not provided")
		}
		return []byte(key), nil
	case err != nil:
		return nil, fmt.Errorf("ssh key file %s: %w", holodeckSSHKey, err)
	case !checked.Mode().IsRegular():
		return nil, fmt.Errorf("ssh key file %s in the workspace is not a regular file", holodeckSSHKey)
	}

	if r.beforeOpenKeyFile != nil {
		r.beforeOpenKeyFile()
	}
	f, err := root.OpenFile(holodeckSSHKey, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open ssh key file %s: %w", holodeckSSHKey, err)
	}
	defer f.Close() //nolint:errcheck // read-only
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("ssh key file %s: %w", holodeckSSHKey, err)
	}
	if !keyFileIsChecked(checked, opened) {
		return nil, fmt.Errorf("ssh key file %s changed while it was opened", holodeckSSHKey)
	}
	key, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read ssh key file %s: %w", holodeckSSHKey, err)
	}
	if err := root.Remove(holodeckSSHKey); err != nil {
		r.log.Warning("Could not remove %s from the workspace: %v", holodeckSSHKey, err)
	}
	return key, nil
}

// keyFileIsChecked reports whether opened, the file an open of the SSH key
// file returned, is checked, the file that passed the check before the
// open, and still a regular file. The device and inode alone do not tell:
// a file system may give a removed file's inode number to the next file it
// creates, such as a FIFO made in its place, which reads as empty.
func keyFileIsChecked(checked, opened fs.FileInfo) bool {
	return opened.Mode().IsRegular() && os.SameFile(checked, opened)
}

// exportCache writes data, the environment the checkpoint records, to
// <ws>/.cache/holodeck.yaml for later workflow steps. The Action never reads
// it back. A failure, a workspace that became a link among them, is logged
// and does not fail the phase.
func (r *runner) exportCache(data []byte) {
	ws, _, err := r.openWorkspace()
	if err == nil {
		err = writeWorkspaceFile(ws, ".cache", "holodeck.yaml", data)
		_ = ws.Close()
	}
	if err != nil {
		r.log.Warning("Could not copy the environment record to the workspace: %v", err)
	}
}

// writeWorkspaceFile writes data to dir/name in the workspace ws, making dir
// when it is missing, so that neither ".." nor a symbolic link leads the
// write out of ws.
func writeWorkspaceFile(ws *os.Root, dir, name string, data []byte) error {
	if err := ws.Mkdir(dir, 0o750); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	f, err := ws.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// saveState appends name=value to the GITHUB_STATE file, which the runner
// creates for the step and passes to the post phase as STATE_<name>.
func saveState(file, name, value string) error {
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // G304: the runner names the file
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "%s=%s\n", name, value); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// installKubeconfig installs the kubeconfig the checkpoint cp holds in the
// workspace as <ws>/kubeconfig, a new regular file, mode 0600, owned by the
// owner and group of the workspace directory. The Action runs as root in its
// container, and the steps after it run on the runner host as the
// workspace's owner, who could not read a file of root's. The file holds the
// endpoint, the CA and, for eks, an exec stanza that runs `aws eks
// get-token`, no credential.
//
// A workflow step may have left anything at <ws>/kubeconfig, a symbolic
// link among them, so the file is written through os.Root under a new
// random name, created exclusively, chowned and synced through its
// descriptor, and renamed over kubeconfig: whatever was there is replaced,
// never followed. The workspace itself must be a directory, not a link,
// as openWorkspace checks. Once the file is in place, cp records that this
// invocation installed it, so that the delete removes it, and no other.
func (r *runner) installKubeconfig(cp *checkpoint.Checkpoint) error {
	data, err := cp.ReadFile(kubeconfigFile)
	if err != nil {
		return fmt.Errorf("read kubeconfig: %w", err)
	}
	ws, info, err := r.openWorkspace()
	if err != nil {
		return err
	}
	defer ws.Close() //nolint:errcheck // closes the directory handle

	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("workspace %s reports no owner", r.workspace)
	}
	uid, gid := int(st.Uid), int(st.Gid)

	suffix, err := checkpoint.NewHandle()
	if err != nil {
		return err
	}
	tmp := "." + kubeconfigFile + "." + suffix
	f, err := ws.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create kubeconfig in the workspace: %w", err)
	}
	if err := r.writeKubeconfig(f, data, uid, gid); err != nil {
		_ = f.Close()
		_ = ws.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = ws.Remove(tmp)
		return fmt.Errorf("write kubeconfig %s: %w", r.kubeconfig(), err)
	}
	if err := ws.Rename(tmp, kubeconfigFile); err != nil {
		_ = ws.Remove(tmp)
		return fmt.Errorf("install kubeconfig %s: %w", r.kubeconfig(), err)
	}
	if err := cp.MarkKubeconfigInstalled(); err != nil {
		return fmt.Errorf("record the installed kubeconfig: %w", err)
	}
	return nil
}

// openWorkspace opens the workspace directory as an os.Root and returns it
// with the directory's file information. os.Root follows a symbolic link
// at the path it opens, so openWorkspace refuses a workspace that is a link
// or not a directory, and checks that the directory it opened is the one
// it checked: a step that replaced the workspace in between makes it fail,
// without waiting when the replacement is a FIFO. Every use of the
// workspace opens it here, so none reads or writes through a link.
func (r *runner) openWorkspace() (*os.Root, os.FileInfo, error) {
	checked, err := os.Lstat(r.workspace)
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace: %w", err)
	}
	if checked.Mode()&fs.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("workspace %s is a symbolic link", r.workspace)
	}
	if !checked.IsDir() {
		return nil, nil, fmt.Errorf("workspace %s is not a directory", r.workspace)
	}
	// "<ws>/." and not ws: resolving it requires ws to be a directory, so a
	// FIFO, or a link to one, swapped in after the check fails with ENOTDIR
	// at once, where os.OpenRoot(ws) would open the FIFO and wait for a
	// writer.
	sep := string(filepath.Separator)
	root, err := r.openRoot(strings.TrimSuffix(r.workspace, sep) + sep + ".")
	if errors.Is(err, syscall.ENOTDIR) {
		return nil, nil, fmt.Errorf("workspace %s changed while it was opened", r.workspace)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open workspace: %w", err)
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, nil, fmt.Errorf("stat workspace: %w", err)
	}
	if !os.SameFile(checked, opened) {
		_ = root.Close()
		return nil, nil, fmt.Errorf("workspace %s changed while it was opened", r.workspace)
	}
	return root, opened, nil
}

// writeKubeconfig writes data to f, the new kubeconfig, gives it to uid and
// gid, and syncs it.
func (r *runner) writeKubeconfig(f *os.File, data []byte, uid, gid int) error {
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write kubeconfig %s: %w", r.kubeconfig(), err)
	}
	if err := r.chown(f, uid, gid); err != nil {
		return fmt.Errorf("chown kubeconfig %s to the workspace owner %d:%d: %w", r.kubeconfig(), uid, gid, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("write kubeconfig %s: %w", r.kubeconfig(), err)
	}
	return nil
}
