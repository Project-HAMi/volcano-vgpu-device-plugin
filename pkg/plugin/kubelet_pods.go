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
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	v1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"

	"volcano.sh/k8s-device-plugin/pkg/util"
)

const (
	podResourcesSocket = "/var/lib/kubelet/pod-resources/kubelet.sock"
	// Same limit as the kubelet's own pod-resources client.
	podResourcesMaxMsgSize = 16 * 1024 * 1024
	podResourcesTimeout    = 2 * time.Second
	// The kubelet accepts 100 lookups per second with a burst of 10.
	podResourcesRetryInterval = 10 * time.Millisecond
)

// kubeletPodLister returns the pods the kubelet holds and their devices.
type kubeletPodLister func(ctx context.Context) ([]*podresourcesapi.PodResources, error)

func newKubeletPodLister(socket string) kubeletPodLister {
	return func(ctx context.Context) ([]*podresourcesapi.PodResources, error) {
		conn, err := grpc.NewClient("unix://"+socket,
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(podResourcesMaxMsgSize)))
		if err != nil {
			return nil, err
		}
		defer func() { _ = conn.Close() }()
		ctx, cancel := context.WithTimeout(ctx, podResourcesTimeout)
		defer cancel()
		client := podresourcesapi.NewPodResourcesListerClient(conn)
		for {
			resp, err := client.List(ctx, &podresourcesapi.ListPodResourcesRequest{})
			if err == nil {
				return resp.GetPodResources(), nil
			}
			if status.Code(err) != codes.ResourceExhausted {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(podResourcesRetryInterval):
			}
		}
	}
}

// waitingForDevices reports which pods the kubelet can be allocating for right
// now. It returns nil when the kubelet cannot tell.
//
// The kubelet adds a pod to its list, admits it, and only then turns to the next
// pod. It records devices when Allocate returns. So during an Allocate call the
// pod being served is in the list with a container that has no devices yet,
// earlier pods have theirs, and later pods are not in the list.
func (plugin *nvidiaDevicePlugin) waitingForDevices(ctx context.Context) func(*v1.Pod) bool {
	if plugin.listKubeletPods == nil {
		return nil
	}
	pods, err := plugin.listKubeletPods(ctx)
	if err != nil {
		klog.Warningf("Failed to list pod resources from the kubelet, matching the pending pod by time: %v", err)
		return nil
	}
	type podName struct{ namespace, name string }
	served := make(map[podName]map[string]bool, len(pods))
	for _, pod := range pods {
		containers := map[string]bool{}
		for _, ctr := range pod.GetContainers() {
			for _, dev := range ctr.GetDevices() {
				if dev.GetResourceName() == util.ResourceName && len(dev.GetDeviceIds()) > 0 {
					containers[ctr.GetName()] = true
				}
			}
		}
		served[podName{pod.GetNamespace(), pod.GetName()}] = containers
	}
	return func(pod *v1.Pod) bool {
		containers, held := served[podName{pod.Namespace, pod.Name}]
		if !held {
			return false
		}
		for _, ctr := range pod.Spec.Containers {
			if _, requested := ctr.Resources.Limits[v1.ResourceName(util.ResourceName)]; requested && !containers[ctr.Name] {
				return true
			}
		}
		return false
	}
}
