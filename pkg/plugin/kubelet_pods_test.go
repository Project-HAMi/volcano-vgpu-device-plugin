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

package plugin

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"

	spec "volcano.sh/k8s-device-plugin/api/config/v1"
	"volcano.sh/k8s-device-plugin/pkg/rm"
	"volcano.sh/k8s-device-plugin/pkg/util"
)

type limitedPodResources struct {
	podresourcesapi.UnimplementedPodResourcesListerServer
	rejects atomic.Int32
	code    codes.Code
}

func (s *limitedPodResources) List(context.Context, *podresourcesapi.ListPodResourcesRequest) (*podresourcesapi.ListPodResourcesResponse, error) {
	if s.rejects.Add(-1) >= 0 {
		return nil, status.Error(s.code, "rejected")
	}
	return &podresourcesapi.ListPodResourcesResponse{PodResources: []*podresourcesapi.PodResources{{Name: "p"}}}, nil
}

func servePodResources(t *testing.T, srv podresourcesapi.PodResourcesListerServer) string {
	t.Helper()
	// t.TempDir() can exceed the unix socket path limit.
	dir, err := os.MkdirTemp("/tmp", "pr")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "kubelet.sock")
	lis, err := net.Listen("unix", socket)
	require.NoError(t, err)
	s := grpc.NewServer()
	podresourcesapi.RegisterPodResourcesListerServer(s, srv)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return socket
}

// The kubelet rejects lookups above 100 per second, which a burst of pods reaches.
func TestKubeletPodListerRetriesRateLimit(t *testing.T) {
	srv := &limitedPodResources{code: codes.ResourceExhausted}
	srv.rejects.Store(3)
	pods, err := newKubeletPodLister(servePodResources(t, srv))(context.Background())
	require.NoError(t, err)
	require.Len(t, pods, 1)
}

func TestKubeletPodListerReturnsOtherErrors(t *testing.T) {
	srv := &limitedPodResources{code: codes.Internal}
	srv.rejects.Store(1)
	_, err := newKubeletPodLister(servePodResources(t, srv))(context.Background())
	require.Equal(t, codes.Internal, status.Code(err))
}

func TestKubeletPodListerGivesUp(t *testing.T) {
	srv := &limitedPodResources{code: codes.ResourceExhausted}
	srv.rejects.Store(1 << 30)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := newKubeletPodLister(servePodResources(t, srv))(ctx)
	require.Error(t, err)
}

func kubeletPod(name string, containers ...*podresourcesapi.ContainerResources) *podresourcesapi.PodResources {
	return &podresourcesapi.PodResources{Namespace: "default", Name: name, Containers: containers}
}

func kubeletContainer(name string, deviceIDs ...string) *podresourcesapi.ContainerResources {
	c := &podresourcesapi.ContainerResources{Name: name, Devices: []*podresourcesapi.ContainerDevices{
		{ResourceName: "volcano.sh/vgpu-memory", DeviceIds: []string{"m-0"}},
	}}
	if len(deviceIDs) > 0 {
		c.Devices = append(c.Devices, &podresourcesapi.ContainerDevices{ResourceName: util.ResourceName, DeviceIds: deviceIDs})
	}
	return c
}

func TestWaitingForDevices(t *testing.T) {
	request := corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceName(util.ResourceName): resource.MustParse("1")}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "p"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "sidecar"}, {Name: "c0", Resources: request}, {Name: "c1", Resources: request},
		}},
	}
	tests := []struct {
		name string
		held []*podresourcesapi.PodResources
		want bool
	}{
		{"kubelet does not hold the pod yet", []*podresourcesapi.PodResources{kubeletPod("other")}, false},
		{"no container has devices", []*podresourcesapi.PodResources{kubeletPod("p", kubeletContainer("sidecar"), kubeletContainer("c0"), kubeletContainer("c1"))}, true},
		{"one container is left", []*podresourcesapi.PodResources{kubeletPod("p", kubeletContainer("sidecar"), kubeletContainer("c0", "d-0"), kubeletContainer("c1"))}, true},
		{"all requests are served", []*podresourcesapi.PodResources{kubeletPod("p", kubeletContainer("sidecar"), kubeletContainer("c0", "d-0"), kubeletContainer("c1", "d-1"))}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plugin := testPlugin(t, func(context.Context) ([]*podresourcesapi.PodResources, error) { return tt.held, nil })
			waiting := plugin.waitingForDevices(context.Background())
			require.NotNil(t, waiting)
			require.Equal(t, tt.want, waiting(pod))
		})
	}
}

func TestWaitingForDevicesUnknown(t *testing.T) {
	require.Nil(t, testPlugin(t, nil).waitingForDevices(context.Background()))
	require.Nil(t, testPlugin(t, func(context.Context) ([]*podresourcesapi.PodResources, error) {
		return nil, errors.New("no socket")
	}).waitingForDevices(context.Background()))
}

// Two pods got different GPUs in the same second. The plugin rejected them as
// ambiguous before it asked the kubelet.
func TestAllocate_ServesThePodTheKubeletIsAdmitting(t *testing.T) {
	t.Setenv("HOOK_PATH", t.TempDir())
	ctx := context.Background()
	fakeClient := newAllocateFailureClient(t, "GPU-1,NVIDIA,1024,25:")
	first, err := fakeClient.CoreV1().Pods("default").Get(ctx, "test-pod", metav1.GetOptions{})
	require.NoError(t, err)
	second := first.DeepCopy()
	second.Name, second.UID, second.ResourceVersion = "second", "second-uid", ""
	second.Annotations[util.AssignedIDsToAllocateAnnotations] = "GPU-2,NVIDIA,2048,25:"
	_, err = fakeClient.CoreV1().Pods("default").Create(ctx, second, metav1.CreateOptions{})
	require.NoError(t, err)

	var held []*podresourcesapi.PodResources
	plugin := testPlugin(t, func(context.Context) ([]*podresourcesapi.PodResources, error) { return held, nil })
	allocate := func(deviceID string) *pluginapi.ContainerAllocateResponse {
		resp, err := plugin.Allocate(ctx, &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{deviceID}}},
		})
		require.NoError(t, err)
		require.Len(t, resp.ContainerResponses, 1)
		return resp.ContainerResponses[0]
	}

	// The kubelet admits the second pod first.
	held = []*podresourcesapi.PodResources{kubeletPod("second", kubeletContainer("ctr-0"))}
	require.Equal(t, "GPU-2", allocate("d-0").Envs[deviceListEnvVar])
	held = []*podresourcesapi.PodResources{
		kubeletPod("second", kubeletContainer("ctr-0", "d-0")), kubeletPod("test-pod", kubeletContainer("ctr-0")),
	}
	require.Equal(t, "GPU-1", allocate("d-1").Envs[deviceListEnvVar])

	for _, name := range []string{"test-pod", "second"} {
		pod, err := fakeClient.CoreV1().Pods("default").Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, util.DeviceBindSuccess, pod.Annotations[util.DeviceBindPhase], name)
	}
}

func testPlugin(t *testing.T, list kubeletPodLister) *nvidiaDevicePlugin {
	t.Helper()
	strategies, err := spec.NewDeviceListStrategies([]string{spec.DeviceListStrategyEnvVar})
	require.NoError(t, err)
	return &nvidiaDevicePlugin{
		rm: &rm.ResourceManagerMock{
			ResourceFunc: func() spec.ResourceName { return spec.ResourceName(util.ResourceName) },
			DevicesFunc:  func() rm.Devices { return rm.Devices{} },
		},
		config: &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{
			Plugin: &spec.PluginCommandLineFlags{DeviceIDStrategy: ptr(spec.DeviceIDStrategyUUID)},
		}}},
		deviceListStrategies: strategies,
		listKubeletPods:      list,
	}
}
