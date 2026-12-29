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

package util

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"volcano.sh/k8s-device-plugin/pkg/util/client"
)

func TestGetPendingPodWaiting(t *testing.T) {
	pod := func(name, devices, time string) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, Annotations: map[string]string{
				AssignedNodeAnnotations:          "n1",
				AssignedIDsToAllocateAnnotations: devices,
				AssignedTimeAnnotations:          time,
				BindTimeAnnotations:              time,
				DeviceBindPhase:                  DeviceBindAllocating,
			}},
			Status: v1.PodStatus{Phase: v1.PodPending},
		}
	}
	failed := pod("failed", "GPU-1,NVIDIA,100,0:", "1")
	failed.Status.Phase = v1.PodFailed
	succeeded := pod("succeeded", "GPU-1,NVIDIA,100,0:", "1")
	succeeded.Status.Phase = v1.PodSucceeded
	client.SetClient(fake.NewClientset(
		failed, succeeded,
		pod("a", "GPU-1,NVIDIA,100,0:", "5"),
		pod("b", "GPU-2,NVIDIA,100,0:", "5"),
		pod("late", "GPU-1,NVIDIA,100,0:", "9"),
	))
	t.Cleanup(client.ResetClient)
	only := func(names ...string) func(*v1.Pod) bool {
		return func(p *v1.Pod) bool {
			for _, n := range names {
				if p.Name == n {
					return true
				}
			}
			return false
		}
	}

	tests := []struct {
		name    string
		waiting func(*v1.Pod) bool
		want    string
	}{
		{"one of two tied pods", only("b"), "b"},
		{"a pod that is not the oldest", only("late"), "late"},
		{"failed and finished pods are skipped", only("failed", "succeeded", "b"), "b"},
		{"several waiting pods", only("late", "b"), ""},
		{"no pod falls back to all pods", only(), ""},
		{"kubelet not asked", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetPendingPod("n1", 1, tt.waiting)
			if tt.want == "" {
				require.ErrorContains(t, err, "ambiguous pending pods")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got.Name)
		})
	}
}
