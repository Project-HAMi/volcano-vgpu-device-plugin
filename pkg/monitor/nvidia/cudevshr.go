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

package nvidia

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	v0 "volcano.sh/k8s-device-plugin/pkg/monitor/nvidia/v0"
	v1 "volcano.sh/k8s-device-plugin/pkg/monitor/nvidia/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"

	"volcano.sh/k8s-device-plugin/pkg/allocation"
)

const SharedRegionMagicFlag = 19920718

type headerT struct {
	initializedFlag int32
	majorVersion    int32
	minorVersion    int32
}

type UsageInfo interface {
	DeviceMax() int
	DeviceNum() int
	DeviceMemoryContextSize(idx int) uint64
	DeviceMemoryModuleSize(idx int) uint64
	DeviceMemoryBufferSize(idx int) uint64
	DeviceMemoryOffset(idx int) uint64
	DeviceMemoryTotal(idx int) uint64
	DeviceSmUtil(idx int) uint64
	IsValidUUID(idx int) bool
	DeviceUUID(idx int) string
	DeviceMemoryLimit(idx int) uint64
	LastKernelTime() int64
	//UsedMemory(idx int) (uint64, error)
	GetPriority() int
	GetRecentKernel() int32
	SetRecentKernel(v int32)
	GetUtilizationSwitch() int32
	SetUtilizationSwitch(v int32)
}

type ContainerUsage struct {
	// PodUID is empty while the container using the cache is unknown.
	PodUID        string
	ContainerName string
	data          []byte
	Info          UsageInfo
}

type ContainerLister struct {
	containerPath string
	containers    map[string]*ContainerUsage
	mutex         sync.Mutex
	clientset     kubernetes.Interface
	// listNodePods, when set, supplies the node Pod snapshot for Update and
	// metrics. Production wires a node-scoped informer so the 5s feedback loop
	// does not List Pods from the API server on every tick.
	listNodePods func() ([]*corev1.Pod, error)
	// listDevices returns the container the kubelet assigned each device to.
	listDevices func() (map[deviceKey]containerRef, error)
	now         func() time.Time
	cacheDirs   map[string]*cacheDir
}

func NewContainerLister() (*ContainerLister, error) {
	hookPath, ok := os.LookupEnv("HOOK_PATH")
	if !ok {
		return nil, fmt.Errorf("HOOK_PATH not set")
	}
	config, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		klog.Errorf("Failed to build kubeconfig: %v", err)
		return nil, err
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Errorf("Failed to build clientset: %v", err)
		return nil, err
	}
	return &ContainerLister{
		containerPath: filepath.Join(hookPath, "/vgpu/containers"),
		containers:    make(map[string]*ContainerUsage),
		clientset:     clientset,
		listDevices: func() (map[deviceKey]containerRef, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return listAssignedDevices(ctx, podResourcesSocket)
		},
		now: time.Now,
	}, nil
}

func (l *ContainerLister) Lock() {
	l.mutex.Lock()
}

func (l *ContainerLister) UnLock() {
	l.mutex.Unlock()
}

func (l *ContainerLister) ListContainers() map[string]*ContainerUsage {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	snapshot := make(map[string]*ContainerUsage, len(l.containers))
	for k, v := range l.containers {
		snapshot[k] = v
	}
	return snapshot
}

func (l *ContainerLister) Clientset() kubernetes.Interface {
	return l.clientset
}

// UseNodePodList installs a cached node Pod snapshot provider (typically a
// node-scoped informer List). Call before Update or metrics collection.
func (l *ContainerLister) UseNodePodList(list func() ([]*corev1.Pod, error)) {
	l.listNodePods = list
}

// ListNodePods returns the current node Pod snapshot. Prefer the injected
// informer cache; fall back to a node-scoped API List when unset.
func (l *ContainerLister) ListNodePods() ([]*corev1.Pod, error) {
	if l.listNodePods != nil {
		return l.listNodePods()
	}
	listOptions := metav1.ListOptions{}
	if nodeName := os.Getenv("NODE_NAME"); nodeName != "" {
		listOptions.FieldSelector = "spec.nodeName=" + nodeName
	}
	pods, err := l.clientset.CoreV1().Pods("").List(context.Background(), listOptions)
	if err != nil {
		return nil, err
	}
	result := make([]*corev1.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		result = append(result, &pods.Items[i])
	}
	return result, nil
}

func (l *ContainerLister) Update() error {
	pods, err := l.ListNodePods()
	if err != nil {
		return err
	}

	livePods := make(map[string]bool, len(pods))
	for _, pod := range pods {
		if pod != nil {
			livePods[string(pod.UID)] = true
		}
	}
	entries, err := os.ReadDir(l.containerPath)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	l.refreshCacheDirs(names, pods, livePods)

	l.mutex.Lock()
	defer l.mutex.Unlock()
	for _, name := range names {
		dirName := filepath.Join(l.containerPath, name)
		d := l.cacheDirs[name]
		if d.removable(l.now(), livePods) {
			klog.Infof("Removing dirname %s in monitorpath", dirName)
			if c, ok := l.containers[name]; ok {
				if err := syscall.Munmap(c.data); err != nil {
					klog.Errorf("munmap %s failed: %v", name, err)
				}
				delete(l.containers, name)
			}
			_ = os.RemoveAll(dirName)
			if err := allocation.Remove(l.containerPath, name); err != nil {
				klog.Errorf("Failed to remove allocation record of %s: %v", name, err)
			}
			continue
		}
		usage, ok := l.containers[name]
		if !ok {
			usage, err = loadCache(dirName)
			if err != nil {
				klog.Errorf("Failed to load cache: %s, error: %v", dirName, err)
				continue
			}
			if usage == nil {
				// no cuInit in container
				continue
			}
			klog.Infof("Adding ctr dirname %s in monitorpath", dirName)
		}
		if ok && usage.PodUID == d.owner.podUID && usage.ContainerName == d.owner.container {
			continue
		}
		// Replace the entry: ListContainers callers may still read the old one.
		updated := *usage
		updated.PodUID, updated.ContainerName = d.owner.podUID, d.owner.container
		l.containers[name] = &updated
	}
	return nil
}

func loadCache(fpath string) (*ContainerUsage, error) {
	klog.Infof("Checking path %s", fpath)
	files, err := os.ReadDir(fpath)
	if err != nil {
		return nil, err
	}
	if len(files) > 2 {
		return nil, errors.New("cache num not matched")
	}
	if len(files) == 0 {
		return nil, nil
	}
	cacheFile := ""
	for _, val := range files {
		if strings.Contains(val.Name(), "libvgpu.so") {
			continue
		}
		if !strings.Contains(val.Name(), ".cache") {
			continue
		}
		cacheFile = filepath.Join(fpath, val.Name())
		break
	}
	if cacheFile == "" {
		klog.Infof("No cache file in %s", fpath)
		return nil, nil
	}
	info, err := os.Stat(cacheFile)
	if err != nil {
		klog.Errorf("Failed to stat cache file: %s, error: %v", cacheFile, err)
		return nil, err
	}
	if info.Size() < int64(unsafe.Sizeof(headerT{})) {
		return nil, fmt.Errorf("cache file size %d too small", info.Size())
	}
	f, err := os.OpenFile(cacheFile, os.O_RDWR, 0666)
	if err != nil {
		klog.Errorf("Failed to open cache file: %s, error: %v", cacheFile, err)
		return nil, err
	}
	defer func(f *os.File) {
		_ = f.Close()
	}(f)
	usage := &ContainerUsage{}
	usage.data, err = syscall.Mmap(int(f.Fd()), 0, int(info.Size()), syscall.PROT_WRITE|syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		klog.Errorf("Failed to mmap cache file: %s, error: %v", cacheFile, err)
		return nil, err
	}
	head := (*headerT)(unsafe.Pointer(&usage.data[0]))
	if head.initializedFlag != SharedRegionMagicFlag {
		_ = syscall.Munmap(usage.data)
		return nil, fmt.Errorf("cache file magic flag not matched")
	}
	if info.Size() == 1197897 {
		usage.Info = v0.CastSpec(usage.data)
	} else if head.majorVersion == 1 {
		usage.Info = v1.CastSpec(usage.data)
	} else {
		_ = syscall.Munmap(usage.data)
		return nil, fmt.Errorf("unknown cache file size %d version %d.%d", info.Size(), head.majorVersion, head.minorVersion)
	}
	return usage, nil
}
