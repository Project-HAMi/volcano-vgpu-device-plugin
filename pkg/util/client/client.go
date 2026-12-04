/*
Copyright 2024 The HAMi Authors.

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

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	pluginflags "volcano.sh/k8s-device-plugin/pkg/flags"
)

var (
	kubeClient kubernetes.Interface
	once       sync.Once
)

// GetClient returns the shared Kubernetes client singleton.
func GetClient() kubernetes.Interface {
	once.Do(func() {
		var err error
		kubeClient, err = NewClient()
		if err != nil {
			klog.Errorf("Failed to initialize Kubernetes client: %v", err)
			panic(err)
		}
	})
	return kubeClient
}

// SetClient overrides the Kubernetes client singleton (primarily for testing).
func SetClient(c kubernetes.Interface) {
	kubeClient = c
	once = sync.Once{}
	once.Do(func() {})
}

// ResetClient resets the Kubernetes client singleton (primarily for testing).
func ResetClient() {
	kubeClient = nil
	once = sync.Once{}
}

// NewClient connects to an API server.
func NewClient() (kubernetes.Interface, error) {
	kubeConfig := os.Getenv("KUBECONFIG")
	if kubeConfig == "" {
		kubeConfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	config, err := clientcmd.BuildConfigFromFlags("", kubeConfig)
	if err != nil {
		klog.Infof("BuildConfigFromFlags failed for file %s: %v using inClusterConfig", kubeConfig, err)
		config, err = rest.InClusterConfig()
		if err != nil {
			klog.Errorf("InClusterConfig Failed for err:%s", err.Error())
			return nil, err
		}
	}
	KubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Errorf("new config error %s", err.Error())
	}
	return KubeClient, err
}

// NewClientWithConfig connects using explicitly provided Kubernetes client settings.
func NewClientWithConfig(clientConfig pluginflags.KubeClientConfig) (kubernetes.Interface, error) {
	qps := float32(clientConfig.KubeAPIQPS)
	if math.IsNaN(float64(qps)) || math.IsInf(float64(qps), 0) || qps <= 0 {
		klog.Warningf("Invalid Kubernetes API QPS %v; falling back to default %v", clientConfig.KubeAPIQPS, rest.DefaultQPS)
		clientConfig.KubeAPIQPS = float64(rest.DefaultQPS)
	}
	if clientConfig.KubeAPIBurst <= 0 {
		klog.Warningf("Invalid Kubernetes API burst %d; falling back to default %d", clientConfig.KubeAPIBurst, rest.DefaultBurst)
		clientConfig.KubeAPIBurst = rest.DefaultBurst
	}

	// Preserve the previous default lookup before falling back to in-cluster credentials.
	if clientConfig.KubeConfig == "" {
		clientConfig.KubeConfig = filepath.Join(os.Getenv("HOME"), ".kube", "config")
	}
	config, err := clientConfig.NewClientSetConfig()
	if err != nil {
		klog.Infof("Out-of-cluster kubeconfig %s failed: %v using inClusterConfig", clientConfig.KubeConfig, err)
		clientConfig.KubeConfig = ""
		config, err = clientConfig.NewClientSetConfig()
		if err != nil {
			klog.Errorf("InClusterConfig Failed for err:%s", err.Error())
			return nil, err
		}
	}
	klog.Infof("Kubernetes client rate limits: QPS=%v, Burst=%d", config.QPS, config.Burst)
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Errorf("new config error %s", err.Error())
	}
	return client, err
}
