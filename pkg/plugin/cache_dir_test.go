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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	spec "volcano.sh/k8s-device-plugin/api/config/v1"
	"volcano.sh/k8s-device-plugin/pkg/allocation"
	"volcano.sh/k8s-device-plugin/pkg/rm"
	"volcano.sh/k8s-device-plugin/pkg/util"
)

func cacheMount(t *testing.T, resp *pluginapi.AllocateResponse) string {
	t.Helper()
	require.Len(t, resp.ContainerResponses, 1)
	for _, m := range resp.ContainerResponses[0].Mounts {
		if m.ContainerPath == "/tmp/vgpu" {
			return m.HostPath
		}
	}
	t.Fatal("no /tmp/vgpu mount")
	return ""
}

// Both calls match the same pod; the second must not touch the first
// directory, which a running container may have mounted.
func TestAllocate_CacheDirectoryPerAllocation(t *testing.T) {
	hookPath := t.TempDir()
	t.Setenv("HOOK_PATH", hookPath)
	strategies, err := spec.NewDeviceListStrategies([]string{spec.DeviceListStrategyEnvVar})
	require.NoError(t, err)
	plugin := &nvidiaDevicePlugin{
		rm: &rm.ResourceManagerMock{
			ResourceFunc: func() spec.ResourceName { return spec.ResourceName(util.ResourceName) },
			DevicesFunc:  func() rm.Devices { return rm.Devices{} },
		},
		config: &spec.Config{Flags: spec.Flags{CommandLineFlags: spec.CommandLineFlags{
			Plugin: &spec.PluginCommandLineFlags{DeviceIDStrategy: ptr(spec.DeviceIDStrategyUUID)},
		}}},
		deviceListStrategies: strategies,
	}
	allocate := func(deviceID string) string {
		newAllocateFailureClient(t, "GPU-1,NVIDIA,1024,25:")
		resp, err := plugin.Allocate(context.Background(), &pluginapi.AllocateRequest{
			ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{deviceID}}},
		})
		require.NoError(t, err)
		return cacheMount(t, resp)
	}

	first := allocate("GPU-1-0")
	require.NoError(t, os.WriteFile(filepath.Join(first, "used.cache"), nil, 0o600))
	second := allocate("GPU-1-1")

	require.NotEqual(t, first, second)
	require.FileExists(t, filepath.Join(first, "used.cache"))
	for dir, id := range map[string]string{first: "GPU-1-0", second: "GPU-1-1"} {
		require.DirExists(t, dir)
		rec, err := allocation.Read(filepath.Join(hookPath, "vgpu", "containers"), filepath.Base(dir))
		require.NoError(t, err)
		require.NotNil(t, rec)
		require.Equal(t, util.ResourceName, rec.ResourceName)
		require.Equal(t, []string{id}, rec.DeviceIDs)
		require.False(t, rec.CreatedAt.IsZero())
	}
}
