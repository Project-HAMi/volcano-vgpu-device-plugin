/*
Copyright 2026 The HAMi Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package client

import (
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	pluginflags "volcano.sh/k8s-device-plugin/pkg/flags"
)

const testKubeconfig = `apiVersion: v1
kind: Config
clusters:
- cluster:
    server: http://127.0.0.1:12345
  name: test
contexts:
- context:
    cluster: test
  name: test
current-context: test
`

// TestNewClientWithoutConfigReturnsError verifies that NewClient returns an error when no configuration is available.
func TestNewClientWithoutConfigReturnsError(t *testing.T) {
	t.Setenv("KUBECONFIG", t.TempDir()+"/missing")
	disableInClusterConfig(t)
	c, err := NewClient()
	if err == nil || c != nil {
		t.Fatalf("expected error and nil client, got client=%v err=%v", c, err)
	}
}

// TestNewClientWithConfigWithoutKubeconfigReturnsError verifies NewClientWithConfig returns an error when neither kubeconfig nor in-cluster config is available.
func TestNewClientWithConfigWithoutKubeconfigReturnsError(t *testing.T) {
	disableInClusterConfig(t)
	c, err := NewClientWithConfig(pluginflags.KubeClientConfig{
		KubeConfig: t.TempDir() + "/missing", KubeAPIQPS: 5, KubeAPIBurst: 10,
	})
	if err == nil || c != nil {
		t.Fatalf("expected error and nil client, got client=%v err=%v", c, err)
	}
}

// TestSetClient verifies that SetClient overrides the singleton returned by GetClient.
func TestSetClient(t *testing.T) {
	t.Cleanup(ResetClient)

	fakeClient := fake.NewClientset()
	SetClient(fakeClient)
	require.Same(t, fakeClient, GetClient(), "GetClient should return the injected client")
}

// TestResetClient verifies that ResetClient clears the singleton client.
func TestResetClient(t *testing.T) {
	fakeClient := fake.NewClientset()
	SetClient(fakeClient)
	require.NotNil(t, GetClient())

	ResetClient()
	require.Nil(t, kubeClient)
}

// TestConfiguredClientIsSharedAndReset verifies concurrent GetClient sharing and re-init after ResetClient with configured rate limits.
func TestConfiguredClientIsSharedAndReset(t *testing.T) {
	ResetClient()
	t.Cleanup(ResetClient)

	path := filepath.Join(t.TempDir(), "config")
	cfg := pluginflags.KubeClientConfig{KubeConfig: path, KubeAPIQPS: 0.001, KubeAPIBurst: 3}

	if err := os.WriteFile(path, []byte(testKubeconfig), 0600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	configured, err := NewClientWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewClientWithConfig: %v", err)
	}
	SetClient(configured)

	const callers = 20
	clients := make([]interface{}, callers)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			clients[i] = GetClient()
		}(i)
	}
	wg.Wait()
	for _, client := range clients {
		require.Same(t, clients[0], client)
	}

	ResetClient()
	reinitialized, err := NewClientWithConfig(cfg)
	if err != nil {
		t.Fatalf("NewClientWithConfig after reset: %v", err)
	}
	SetClient(reinitialized)
	require.NotSame(t, clients[0], reinitialized)
	assertClientQPS(t, GetClient(), 0.001)
}

// TestDefaultKubeconfigLookup verifies NewClientWithConfig uses ~/.kube/config when KubeConfig is unset.
func TestDefaultKubeconfigLookup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	disableInClusterConfig(t)
	path := filepath.Join(home, ".kube", "config")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("mkdir .kube: %v", err)
	}
	if err := os.WriteFile(path, []byte(testKubeconfig), 0600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	client, err := NewClientWithConfig(pluginflags.KubeClientConfig{KubeAPIQPS: 2, KubeAPIBurst: 3})
	if err != nil {
		t.Fatalf("NewClientWithConfig: %v", err)
	}
	assertClientQPS(t, client, 2)
}

// TestNewClientWithConfigAppliesRateLimits verifies QPS validation and defaults on the REST client rate limiter.
func TestNewClientWithConfigAppliesRateLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(testKubeconfig), 0600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	tests := []struct {
		name    string
		qps     float64
		burst   int
		wantQPS float32
	}{
		{name: "configured", qps: 0.001, burst: 3, wantQPS: 0.001},
		{name: "zero", qps: 0, burst: 0, wantQPS: 5},
		{name: "negative", qps: -1, burst: -1, wantQPS: 5},
		{name: "nan", qps: math.NaN(), burst: 3, wantQPS: 5},
		{name: "overflow", qps: math.MaxFloat64, burst: 3, wantQPS: 5},
		{name: "underflow", qps: math.SmallestNonzeroFloat64, burst: 3, wantQPS: 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewClientWithConfig(pluginflags.KubeClientConfig{
				KubeConfig: path, KubeAPIQPS: tt.qps, KubeAPIBurst: tt.burst,
			})
			if err != nil {
				t.Fatalf("NewClientWithConfig: %v", err)
			}
			limiter := client.CoreV1().RESTClient().GetRateLimiter()
			if limiter == nil {
				t.Fatal("rate limiter is nil")
			}
			assertClientQPS(t, client, tt.wantQPS)
		})
	}
}

func disableInClusterConfig(t *testing.T) {
	t.Helper()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
}

func assertClientQPS(t *testing.T, client kubernetes.Interface, want float32) {
	t.Helper()
	got := client.CoreV1().RESTClient().GetRateLimiter().QPS()
	if got != want {
		t.Fatalf("QPS: got %v want %v", got, want)
	}
}
