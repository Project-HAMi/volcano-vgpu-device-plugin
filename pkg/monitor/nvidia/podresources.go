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
	"errors"
	"io/fs"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"
)

const (
	// The monitor container has the host's /var mounted at /hostvar.
	podResourcesSocket = "/hostvar/lib/kubelet/pod-resources/kubelet.sock"
	// Same limit as the kubelet's own pod-resources client.
	podResourcesMaxMsgSize = 16 * 1024 * 1024
	// The feedback loop waits for the answer, and the next pass retries.
	podResourcesTimeout = 2 * time.Second
)

// errPodResourcesUnavailable means the kubelet socket is not mounted here.
var errPodResourcesUnavailable = errors.New("kubelet pod-resources socket not found")

type deviceKey struct {
	resourceName string
	deviceID     string
}

type containerRef struct {
	namespace string
	pod       string
	container string
}

// listAssignedDevices asks the kubelet which container holds each device.
func listAssignedDevices(ctx context.Context, socket string) (map[deviceKey]containerRef, error) {
	if _, err := os.Stat(socket); errors.Is(err, fs.ErrNotExist) {
		return nil, errPodResourcesUnavailable
	}
	conn, err := grpc.NewClient("unix://"+socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(podResourcesMaxMsgSize)))
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	resp, err := podresourcesapi.NewPodResourcesListerClient(conn).List(ctx, &podresourcesapi.ListPodResourcesRequest{})
	if err != nil {
		return nil, err
	}
	assigned := map[deviceKey]containerRef{}
	for _, pod := range resp.GetPodResources() {
		for _, ctr := range pod.GetContainers() {
			for _, dev := range ctr.GetDevices() {
				for _, id := range dev.GetDeviceIds() {
					assigned[deviceKey{dev.GetResourceName(), id}] = containerRef{pod.GetNamespace(), pod.GetName(), ctr.GetName()}
				}
			}
		}
	}
	return assigned, nil
}
