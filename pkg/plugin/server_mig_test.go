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
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	spec "volcano.sh/k8s-device-plugin/api/config/v1"
	"volcano.sh/k8s-device-plugin/pkg/cdi"
	"volcano.sh/k8s-device-plugin/pkg/config"
	"volcano.sh/k8s-device-plugin/pkg/mpsv3"
	"volcano.sh/k8s-device-plugin/pkg/rm"
	"volcano.sh/k8s-device-plugin/pkg/util"
	"volcano.sh/k8s-device-plugin/pkg/util/client"
)

// mockNvmlError mocks nvml.Interface returning ERROR_NOT_FOUND on device handle lookups.
type mockNvmlError struct {
	nvml.Interface
}

// DeviceGetHandleByUUID returns ERROR_NOT_FOUND for all device lookups.
func (mockNvmlError) DeviceGetHandleByUUID(string) (nvml.Device, nvml.Return) {
	return nil, nvml.ERROR_NOT_FOUND
}

// mockDeviceSuccess mocks nvml.Device returning valid model name and index.
type mockDeviceSuccess struct {
	nvml.Device
}

// GetName returns a dummy device model name and SUCCESS.
func (mockDeviceSuccess) GetName() (string, nvml.Return) {
	return "NVIDIA A100-SXM4-40GB", nvml.SUCCESS
}

// GetIndex returns a dummy device index and SUCCESS.
func (mockDeviceSuccess) GetIndex() (int, nvml.Return) {
	return 0, nvml.SUCCESS
}

// mockNvmlWithDevice mocks nvml.Interface returning a valid parent GPU but failing MIG handle lookup.
type mockNvmlWithDevice struct {
	nvml.Interface
}

// DeviceGetHandleByUUID returns a mock device handle and SUCCESS.
func (mockNvmlWithDevice) DeviceGetHandleByUUID(string) (nvml.Device, nvml.Return) {
	return mockDeviceSuccess{}, nvml.SUCCESS
}

// DeviceGetMigDeviceHandleByIndex returns ERROR_NOT_FOUND for MIG device handle lookup.
func (mockNvmlWithDevice) DeviceGetMigDeviceHandleByIndex(nvml.Device, int) (nvml.Device, nvml.Return) {
	return nil, nvml.ERROR_NOT_FOUND
}

// TestGetContainerDeviceStrArray_NonMIG verifies non-MIG devices are returned unmodified without NVML lookups.
func TestGetContainerDeviceStrArray_NonMIG(t *testing.T) {
	config.SetNvml(mockNvmlError{})
	t.Cleanup(config.ResetNvml)

	plugin := &nvidiaDevicePlugin{}
	devices := util.ContainerDevices{
		{UUID: "GPU-1234"},
		{UUID: "GPU-5678"},
	}

	result, err := plugin.GetContainerDeviceStrArray(devices)
	require.NoError(t, err)
	assert.Equal(t, []string{"GPU-1234", "GPU-5678"}, result)
}

// TestGetContainerDeviceStrArray_MIGLookupError verifies error propagation when GPU UUID lookup fails.
func TestGetContainerDeviceStrArray_MIGLookupError(t *testing.T) {
	config.SetNvml(mockNvmlError{})
	t.Cleanup(config.ResetNvml)

	plugin := &nvidiaDevicePlugin{}
	devices := util.ContainerDevices{
		{UUID: "GPU-invalid[0]"},
	}

	// Must return error, not panic
	result, err := plugin.GetContainerDeviceStrArray(devices)
	assert.Error(t, err)
	assert.Nil(t, result)
}

// TestGetContainerDeviceStrArray_MIGTemplateError verifies error propagation when MIG template generation fails.
func TestGetContainerDeviceStrArray_MIGTemplateError(t *testing.T) {
	config.SetNvml(mockNvmlWithDevice{})
	t.Cleanup(config.ResetNvml)

	plugin := &nvidiaDevicePlugin{}
	devices := util.ContainerDevices{
		{UUID: "GPU-test[0]"},
	}

	result, err := plugin.GetContainerDeviceStrArray(devices)
	assert.Error(t, err)
	assert.Nil(t, result)
	assert.Contains(t, err.Error(), "failed to generate MIG template")
}

// newAllocateFailureClient installs a fake client holding a node lock and a
// pending pod that is assigned the given devices.
func newAllocateFailureClient(t *testing.T, devices string) *fake.Clientset {
	t.Helper()
	const testNode = "test-node"
	t.Setenv("NODE_NAME", testNode)

	origResource := util.ResourceName
	util.ResourceName = "volcano.sh/vgpu-number"
	t.Cleanup(func() { util.ResourceName = origResource })

	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "test-pod-uid",
			Annotations: map[string]string{
				util.AssignedNodeAnnotations:          testNode,
				util.AssignedIDsToAllocateAnnotations: devices,
				util.AssignedTimeAnnotations:          time.Now().Format(time.RFC3339),
				util.DeviceBindPhase:                  util.DeviceBindAllocating,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: testNode,
			Containers: []corev1.Container{
				{Name: "ctr-0", Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{corev1.ResourceName(util.ResourceName): resource.MustParse("1")},
				}},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}

	node := &corev1.Node{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"},
		ObjectMeta: metav1.ObjectMeta{
			Name: testNode,
			Annotations: map[string]string{
				util.VGPUDeviceName: time.Now().Format(time.RFC3339),
			},
		},
	}

	fakeClient := fake.NewClientset(node, pod)
	podResource := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	fakeClient.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchAction := action.(k8stesting.PatchAction)
		var patchData struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(patchAction.GetPatch(), &patchData); err != nil {
			return true, nil, err
		}
		obj, err := fakeClient.Tracker().Get(podResource, patchAction.GetNamespace(), patchAction.GetName())
		if err != nil {
			return true, nil, err
		}
		p := obj.(*corev1.Pod).DeepCopy()
		if p.Annotations == nil {
			p.Annotations = make(map[string]string)
		}
		for k, v := range patchData.Metadata.Annotations {
			p.Annotations[k] = v
		}
		if err := fakeClient.Tracker().Update(podResource, p, patchAction.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, p, nil
	})

	client.SetClient(fakeClient)
	t.Cleanup(client.ResetClient)
	return fakeClient
}

// assertAllocationFailed checks that the pod is marked failed and the node lock is gone.
func assertAllocationFailed(t *testing.T, fakeClient *fake.Clientset) {
	t.Helper()
	updatedPod, err := fakeClient.CoreV1().Pods("default").Get(context.Background(), "test-pod", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, util.DeviceBindFailed, updatedPod.Annotations[util.DeviceBindPhase],
		"pod device bind phase should be marked failed")

	updatedNode, err := fakeClient.CoreV1().Nodes().Get(context.Background(), "test-node", metav1.GetOptions{})
	require.NoError(t, err)
	_, hasLock := updatedNode.Annotations[util.VGPUDeviceName]
	assert.False(t, hasLock, "node lock should be released")
}

// TestAllocate_MIGLookupError_PodAllocationFailed verifies that when device resolution fails during Allocate
// for a MIG device request, Allocate calls PodAllocationFailed, releases the node lock, marks the pod as
// failed, and returns an error without panicking.
func TestAllocate_MIGLookupError_PodAllocationFailed(t *testing.T) {
	config.SetNvml(mockNvmlError{})
	t.Cleanup(config.ResetNvml)

	fakeClient := newAllocateFailureClient(t, "GPU-invalid[0],NVIDIA,1000,10:")

	plugin := &nvidiaDevicePlugin{
		rm: &rm.ResourceManagerMock{
			ResourceFunc: func() spec.ResourceName { return spec.ResourceName(util.ResourceName) },
		},
	}

	reqs := &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{
			{
				DevicesIds: []string{"test-gpu"},
			},
		},
	}

	resp, err := plugin.Allocate(context.Background(), reqs)
	require.Error(t, err, "Allocate should return error when MIG device lookup fails")
	assert.Contains(t, err.Error(), "failed to get index and type from UUID GPU-invalid[0]")
	assert.Equal(t, &pluginapi.AllocateResponse{}, resp)

	assertAllocationFailed(t, fakeClient)
}

// TestAllocate_AllocateResponseError_PodAllocationFailed verifies that a failing
// CDI response on the non-MIG path also marks the pod failed and releases the node lock.
func TestAllocate_AllocateResponseError_PodAllocationFailed(t *testing.T) {
	fakeClient := newAllocateFailureClient(t, "GPU-bad!x,NVIDIA,1000,10:")

	strategies, err := spec.NewDeviceListStrategies([]string{spec.DeviceListStrategyCDIAnnotations})
	require.NoError(t, err)
	plugin := &nvidiaDevicePlugin{
		rm: &rm.ResourceManagerMock{
			ResourceFunc: func() spec.ResourceName { return spec.ResourceName(util.ResourceName) },
		},
		config: &spec.Config{
			Flags: spec.Flags{
				CommandLineFlags: spec.CommandLineFlags{
					Plugin: &spec.PluginCommandLineFlags{
						DeviceIDStrategy: ptr(spec.DeviceIDStrategyUUID),
					},
				},
			},
		},
		cdiHandler: &cdi.InterfaceMock{
			QualifiedNameFunc:     func(c, s string) string { return "nvidia.com/" + c + "=" + s },
			AdditionalDevicesFunc: func() []string { return nil },
		},
		deviceListStrategies: strategies,
	}

	reqs := &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{
			{
				DevicesIds: []string{"test-gpu"},
			},
		},
	}

	resp, err := plugin.Allocate(context.Background(), reqs)
	require.ErrorContains(t, err, "failed to get allocate response")
	assert.Nil(t, resp)

	assertAllocationFailed(t, fakeClient)
}

// TestAllocate_MPSV3ReleasesDeletedPodFirst verifies that a pod deleted since the last
// reconcile does not fail the next allocation with its leftover sharing mode.
func TestAllocate_MPSV3ReleasesDeletedPodFirst(t *testing.T) {
	const gpu = "GPU-1"
	ctx := context.Background()
	fakeClient := newAllocateFailureClient(t, gpu+",NVIDIA,1024,25:")
	pod, err := fakeClient.CoreV1().Pods("default").Get(ctx, "test-pod", metav1.GetOptions{})
	require.NoError(t, err)
	pod.Annotations[mpsv3.MPSV3SMCountAnnotation] = "20"
	_, err = fakeClient.CoreV1().Pods("default").Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)

	origMode := config.Mode
	config.Mode = mpsv3.OperatingModeMPSV3
	t.Cleanup(func() { config.Mode = origMode })

	// t.TempDir() is too long for the MPS socket path.
	root, err := os.MkdirTemp("", "mp")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	mgr := mpsv3.NewManager(
		mpsv3.WithRoot(filepath.Join(root, "m")),
		mpsv3.WithCDIRoot(filepath.Join(root, "cdi")),
		mpsv3.WithGeometry(map[string]mpsv3.MPSV3Geometry{gpu: {SMs: 82, Chunk: 2}}),
		mpsv3.WithCommandRunner(func(context.Context, ...string) (string, error) { return "", nil }),
	)
	require.NoError(t, mgr.Start(ctx, map[string]bool{"gone": true}))
	t.Cleanup(mgr.Close)
	allocator := mpsv3.NewAllocator(mgr)
	require.NoError(t, allocator.Allocate(ctx,
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "gone"}}, corev1.Container{Name: "c"},
		util.ContainerDevices{{UUID: gpu, Usedmem: 1024, Usedcores: 50}}, &pluginapi.ContainerAllocateResponse{}))

	plugin := &nvidiaDevicePlugin{
		rm: &rm.ResourceManagerMock{
			ResourceFunc:        func() spec.ResourceName { return spec.ResourceName(util.ResourceName) },
			ValidateRequestFunc: func(rm.AnnotatedIDs) error { return nil },
		},
		config: &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{
			Plugin: &spec.PluginCommandLineFlags{DeviceIDStrategy: ptr(spec.DeviceIDStrategyUUID)},
		}}},
		cdiHandler: &cdi.InterfaceMock{
			QualifiedNameFunc: func(c, s string) string { return "nvidia.com/" + c + "=" + s },
		},
		deviceListStrategies: spec.DeviceListStrategies{"envvar": true},
		mpsv3:                allocator,
	}

	resp, err := plugin.Allocate(ctx, &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{"test-gpu"}}},
	})
	require.NoError(t, err)
	require.Len(t, resp.ContainerResponses, 1)
	require.Len(t, resp.ContainerResponses[0].CdiDevices, 1)
}
