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

package nvidia

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

type fakePodResources struct {
	podresourcesapi.UnimplementedPodResourcesListerServer
	pods []*podresourcesapi.PodResources
}

func (f *fakePodResources) List(context.Context, *podresourcesapi.ListPodResourcesRequest) (*podresourcesapi.ListPodResourcesResponse, error) {
	return &podresourcesapi.ListPodResourcesResponse{PodResources: f.pods}, nil
}

func TestListAssignedDevices(t *testing.T) {
	// t.TempDir() can exceed the unix socket path limit.
	dir, err := os.MkdirTemp("/tmp", "pr")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "kubelet.sock")
	lis, err := net.Listen("unix", socket)
	require.NoError(t, err)
	srv := grpc.NewServer()
	podresourcesapi.RegisterPodResourcesListerServer(srv, &fakePodResources{pods: []*podresourcesapi.PodResources{{
		Name: "p", Namespace: "ns",
		Containers: []*podresourcesapi.ContainerResources{{
			Name: "c",
			Devices: []*podresourcesapi.ContainerDevices{
				{ResourceName: "volcano.sh/vgpu-number", DeviceIds: []string{"GPU-1-0", "GPU-1-1"}},
				{ResourceName: "volcano.sh/vgpu-memory", DeviceIds: []string{"GPU-1-0"}},
			},
		}},
	}}})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := listAssignedDevices(ctx, socket)
	require.NoError(t, err)
	ref := containerRef{"ns", "p", "c"}
	require.Equal(t, map[deviceKey]containerRef{
		{"volcano.sh/vgpu-number", "GPU-1-0"}: ref,
		{"volcano.sh/vgpu-number", "GPU-1-1"}: ref,
		{"volcano.sh/vgpu-memory", "GPU-1-0"}: ref,
	}, got)
}

func TestListAssignedDevicesWithoutSocket(t *testing.T) {
	_, err := listAssignedDevices(context.Background(), filepath.Join(t.TempDir(), "kubelet.sock"))
	require.ErrorIs(t, err, errPodResourcesUnavailable)
}
