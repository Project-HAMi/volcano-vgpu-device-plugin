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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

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
	setWaitingPodTimeout(t, 20*time.Millisecond)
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

func setWaitingPodTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	oldTimeout, oldInterval := waitingPodTimeout, waitingPodInterval
	waitingPodTimeout, waitingPodInterval = timeout, time.Millisecond
	t.Cleanup(func() { waitingPodTimeout, waitingPodInterval = oldTimeout, oldInterval })
}

func waitingPod(name, devices string) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, Annotations: map[string]string{
			AssignedNodeAnnotations:          "n1",
			AssignedIDsToAllocateAnnotations: devices,
			AssignedTimeAnnotations:          "5",
			BindTimeAnnotations:              "5",
			DeviceBindPhase:                  DeviceBindAllocating,
		}},
		Status: v1.PodStatus{Phase: v1.PodPending},
	}
}

// The kubelet rejected a pod, but its Failed status reaches the API later.
func TestGetPendingPodRejectedPodStillPending(t *testing.T) {
	setWaitingPodTimeout(t, 10*time.Second)
	rejected := waitingPod("rejected", "GPU-1,NVIDIA,100,0:")
	cs := fake.NewClientset(rejected, waitingPod("next", "GPU-2,NVIDIA,100,0:"))
	lists := 0
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if lists++; lists == 3 {
			failed := rejected.DeepCopy()
			failed.Status.Phase = v1.PodFailed
			require.NoError(t, cs.Tracker().Update(v1.SchemeGroupVersion.WithResource("pods"), failed, "ns"))
		}
		return false, nil, nil
	})
	client.SetClient(cs)
	t.Cleanup(client.ResetClient)

	got, err := GetPendingPod("n1", 1, func(*v1.Pod) bool { return true })
	require.NoError(t, err)
	require.Equal(t, "next", got.Name)
	require.Equal(t, 3, lists)
}

// The API server stops answering while the plugin checks the pods again.
func TestGetPendingPodStalledAPI(t *testing.T) {
	setWaitingPodTimeout(t, 200*time.Millisecond)
	pods, err := json.Marshal(v1.PodList{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"},
		Items:    []v1.Pod{*waitingPod("a", "GPU-1,NVIDIA,100,0:"), *waitingPod("b", "GPU-2,NVIDIA,100,0:")},
	})
	require.NoError(t, err)
	var lists atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lists.Add(1) > 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(pods)
	}))
	t.Cleanup(srv.Close)
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL})
	require.NoError(t, err)
	client.SetClient(cs)
	t.Cleanup(client.ResetClient)

	start := time.Now()
	_, err = GetPendingPod("n1", 1, func(*v1.Pod) bool { return true })
	require.ErrorContains(t, err, "ambiguous pending pods")
	require.Less(t, time.Since(start), 3*time.Second)
	require.EqualValues(t, 2, lists.Load())
}
