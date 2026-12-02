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

package eks

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed" // devicePluginManifest
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/holodeck/api/holodeck/v1alpha1"
)

const (
	// DevicePluginVersion is the NVIDIA k8s-device-plugin release Holodeck
	// installs on node groups with an NVIDIA AMI.
	DevicePluginVersion = "v0.19.3"
	// DevicePluginImage is the device plugin image, pinned to the digest of
	// the v0.19.3 image index (linux/amd64 and linux/arm64) on nvcr.io. The
	// embedded manifest carries the same reference.
	DevicePluginImage = "nvcr.io/nvidia/k8s-device-plugin:" + DevicePluginVersion +
		"@sha256:25cc340fe6fd53c101e16fc452f503e7a92c219c64a80ed5381784b522dbbf77"

	// devicePluginReadyTimeout bounds the wait for every scheduled device
	// plugin pod to be ready.
	devicePluginReadyTimeout = 10 * time.Minute
	// devicePluginPollInterval is the delay between two DaemonSet reads.
	devicePluginPollInterval = 10 * time.Second

	// kubeAPITimeout bounds each request to the cluster's Kubernetes API.
	kubeAPITimeout = 30 * time.Second
	// maxKubeAPIResponse bounds how much of a response is read.
	maxKubeAPIResponse = 1 << 20
	// maxErrorBody bounds how much of an error response goes into an error.
	maxErrorBody = 512
)

// devicePluginManifest is upstream deployments/static/nvidia-device-plugin.yml
// at DevicePluginVersion with the image pinned to DevicePluginImage; its
// header records the source.
//
//go:embed manifests/nvidia-device-plugin.yml
var devicePluginManifest []byte

// devicePluginWanted reports whether Create installs the NVIDIA device
// plugin: some node group has an NVIDIA AMI, and spec.eks.devicePlugin.install
// is not false.
func (p *Provider) devicePluginWanted(amiTypes map[string]ekstypes.AMITypes) bool {
	if !slices.ContainsFunc(slices.Collect(maps.Values(amiTypes)), isNVIDIAAMI) {
		return false
	}
	if !p.env.Spec.EKS.DevicePluginEnabled() {
		p.log.Info("spec.eks.devicePlugin.install is false; not installing the NVIDIA device plugin on cluster %s",
			p.clusterName)
		return false
	}
	return true
}

// installDevicePlugin applies the NVIDIA device plugin DaemonSet, restricted
// to the nodes labelled DevicePluginLabel "true", through the Kubernetes API
// of st's cluster, and waits until each of its scheduled pods is ready. A
// DaemonSet of that name that already exists counts as installed.
func (p *Provider) installDevicePlugin(ctx context.Context, st *v1alpha1.EKSStatus) error {
	if err := p.applyDevicePlugin(ctx, st.ClusterName); err != nil {
		return fmt.Errorf("install nvidia device plugin on cluster %s: %w", st.ClusterName, err)
	}
	return nil
}

func (p *Provider) applyDevicePlugin(ctx context.Context, cluster string) error {
	ds, err := devicePluginDaemonSet()
	if err != nil {
		return err
	}
	access, err := p.describeAccess(ctx, cluster)
	if err != nil {
		return err
	}
	api, err := newKubeAPI(cluster, access)
	if err != nil {
		return err
	}
	defer api.client.CloseIdleConnections()

	p.log.Info("Installing the NVIDIA device plugin %s on cluster %s", DevicePluginVersion, cluster)
	token, err := p.kubeToken(ctx, cluster)
	if err != nil {
		return err
	}
	resp, err := api.do(ctx, http.MethodPost, ds.collectionPath(), token, ds.body)
	if err != nil {
		return fmt.Errorf("create daemonset %s: %w", ds.ref(), err)
	}
	switch resp.code {
	case http.StatusCreated:
	case http.StatusConflict:
		p.log.Info("DaemonSet %s already exists on cluster %s", ds.ref(), cluster)
	default:
		return fmt.Errorf("create daemonset %s: %s", ds.ref(), resp)
	}
	return p.waitDaemonSetReady(ctx, api, cluster, ds)
}

// waitDaemonSetReady reads ds every devicePluginPollInterval until it has
// scheduled pods and all of them are ready, for up to
// devicePluginReadyTimeout.
func (p *Provider) waitDaemonSetReady(ctx context.Context, api *kubeAPI, cluster string, ds daemonSet) error {
	start := p.now()
	for {
		token, err := p.kubeToken(ctx, cluster)
		if err != nil {
			return err
		}
		resp, err := api.do(ctx, http.MethodGet, ds.objectPath(), token, nil)
		if err != nil {
			return fmt.Errorf("get daemonset %s: %w", ds.ref(), err)
		}
		if resp.code != http.StatusOK {
			return fmt.Errorf("get daemonset %s: %s", ds.ref(), resp)
		}
		var got struct {
			Status struct {
				DesiredNumberScheduled int32 `json:"desiredNumberScheduled"`
				NumberReady            int32 `json:"numberReady"`
			} `json:"status"`
		}
		if err := json.Unmarshal(resp.body, &got); err != nil {
			return fmt.Errorf("decode daemonset %s: %w", ds.ref(), err)
		}
		desired, ready := got.Status.DesiredNumberScheduled, got.Status.NumberReady
		if desired > 0 && ready == desired {
			p.log.Info("The NVIDIA device plugin is ready on cluster %s (%d/%d pods)", cluster, ready, desired)
			return nil
		}
		if p.now().Sub(start) >= devicePluginReadyTimeout {
			return fmt.Errorf("daemonset %s not ready after %s (%d/%d ready)",
				ds.ref(), devicePluginReadyTimeout, ready, desired)
		}
		p.log.Info("Waiting for daemonset %s on cluster %s: %d/%d pods ready", ds.ref(), cluster, ready, desired)
		if err := p.sleep(ctx, devicePluginPollInterval); err != nil {
			return fmt.Errorf("wait for daemonset %s: %w", ds.ref(), err)
		}
	}
}

// kubeToken returns a fresh bearer token for cluster. Each request gets its
// own, so a long wait never sends an expired one.
func (p *Provider) kubeToken(ctx context.Context, cluster string) (string, error) {
	token, err := p.tokenSource(ctx, cluster)
	if err != nil {
		return "", fmt.Errorf("get eks token: %w", err)
	}
	return token, nil
}

// daemonSet is a DaemonSet ready to post.
type daemonSet struct {
	namespace, name string
	body            []byte
}

func (d daemonSet) ref() string { return d.namespace + "/" + d.name }

func (d daemonSet) collectionPath() string {
	return "/apis/apps/v1/namespaces/" + d.namespace + "/daemonsets"
}

func (d daemonSet) objectPath() string { return d.collectionPath() + "/" + d.name }

// devicePluginDaemonSet returns the embedded device plugin DaemonSet with
// spec.template.spec.nodeSelector set to DevicePluginLabel "true". The rest
// of the manifest is posted as upstream wrote it, so it is decoded into
// generic values rather than a type that would drop unknown fields.
func devicePluginDaemonSet() (daemonSet, error) {
	var obj map[string]any
	if err := yaml.Unmarshal(devicePluginManifest, &obj); err != nil {
		return daemonSet{}, fmt.Errorf("parse the embedded device plugin manifest: %w", err)
	}
	meta, _ := nestedMap(obj, "metadata")
	name, _ := meta["name"].(string)
	namespace, _ := meta["namespace"].(string)
	podSpec, ok := nestedMap(obj, "spec", "template", "spec")
	if name == "" || namespace == "" || !ok {
		return daemonSet{}, errors.New("the embedded device plugin manifest lacks metadata.name, metadata.namespace or spec.template.spec")
	}
	podSpec["nodeSelector"] = map[string]any{DevicePluginLabel: "true"}
	body, err := json.Marshal(obj)
	if err != nil {
		return daemonSet{}, fmt.Errorf("encode the device plugin daemonset: %w", err)
	}
	return daemonSet{namespace: namespace, name: name, body: body}, nil
}

// nestedMap returns the map at keys inside obj.
func nestedMap(obj map[string]any, keys ...string) (map[string]any, bool) {
	m := obj
	for _, k := range keys {
		next, ok := m[k].(map[string]any)
		if !ok {
			return nil, false
		}
		m = next
	}
	return m, true
}

// kubeAPI sends requests to a cluster's Kubernetes API over TLS verified
// against the cluster's CA. It never logs a request: the Authorization
// header carries the EKS token.
type kubeAPI struct {
	endpoint string
	client   *http.Client
}

// newKubeAPI returns a client for the API at access.endpoint that trusts
// only access's CA.
func newKubeAPI(cluster string, access clusterAccess) (*kubeAPI, error) {
	caPEM, err := base64.StdEncoding.DecodeString(access.caData)
	if err != nil {
		return nil, fmt.Errorf("decode certificate authority of cluster %s: %w", cluster, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("certificate authority of cluster %s holds no PEM certificate", cluster)
	}
	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &kubeAPI{
		endpoint: strings.TrimSuffix(access.endpoint, "/"),
		client:   &http.Client{Transport: transport, Timeout: kubeAPITimeout},
	}, nil
}

// kubeResponse is the status and body of an API response.
type kubeResponse struct {
	code   int
	status string
	body   []byte
}

// String returns the status and the start of the body, for errors.
func (r *kubeResponse) String() string {
	body := strings.TrimSpace(string(r.body[:min(len(r.body), maxErrorBody)]))
	if body == "" {
		return r.status
	}
	return r.status + ": " + body
}

// do sends method path with token as the bearer token, and body as JSON
// when it is not nil. The error of a request that got no response names
// the method and URL, never the token.
func (k *kubeAPI) do(ctx context.Context, method, path, token string, body []byte) (*kubeResponse, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.endpoint+path, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.client.Do(req)
	if err != nil {
		// A *url.Error: it names the method and URL.
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }() //nolint:errcheck // the body is fully read or abandoned
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxKubeAPIResponse))
	if err != nil {
		return nil, fmt.Errorf("read %s %s response: %w", method, path, err)
	}
	return &kubeResponse{code: resp.StatusCode, status: resp.Status, body: data}, nil
}
