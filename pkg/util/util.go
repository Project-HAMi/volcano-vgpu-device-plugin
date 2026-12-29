/*
Copyright 2023 The Volcano Authors.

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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/urfave/cli/v2"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"sigs.k8s.io/yaml"
	"tags.cncf.io/container-device-interface/specs-go"
	"volcano.sh/k8s-device-plugin/pkg/config"
	"volcano.sh/k8s-device-plugin/pkg/util/client"
	"volcano.sh/k8s-device-plugin/pkg/util/nodelock"
)

var DevicesToHandle []string

func init() {
	DevicesToHandle = []string{}
	DevicesToHandle = append(DevicesToHandle, NvidiaGPUCommonWord)
}

func GetNode(nodename string) (*v1.Node, error) {
	n, err := client.GetClient().CoreV1().Nodes().Get(context.Background(), nodename, metav1.GetOptions{})
	return n, err
}

// Kubelets before 1.34 keep listing a pod they rejected, and it stays Pending in
// the API until its status is written. Check again for this long before failing.
var (
	waitingPodTimeout  = 2 * time.Second
	waitingPodInterval = 250 * time.Millisecond
)

// GetPendingPod finds the pod an Allocate call is for. waiting reports whether
// the kubelet can be allocating for a pod, and is nil when that is unknown.
func GetPendingPod(node string, gpuAmount int, waiting func(*v1.Pod) bool) (*v1.Pod, error) {
	listOptions := metav1.ListOptions{}
	if node != "" {
		listOptions.FieldSelector = "spec.nodeName=" + node
	}
	podList, err := client.GetClient().CoreV1().Pods("").List(context.Background(), listOptions)
	if err != nil {
		return nil, err
	}

	if waiting != nil {
		ctx, cancel := context.WithTimeout(context.Background(), waitingPodTimeout)
		defer cancel()
		for {
			pod, err := findWaitingPod(podList.Items, node, gpuAmount, waiting)
			if pod != nil {
				return pod, nil
			}
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, err
			case <-time.After(waitingPodInterval):
			}
			pods, listErr := client.GetClient().CoreV1().Pods("").List(ctx, listOptions)
			if listErr != nil {
				klog.Warningf("Failed to list the waiting pods again: %v", listErr)
				return nil, err
			}
			podList = pods
		}
		klog.Warningf("The kubelet reports no pod waiting for %d devices, matching the pending pod by time", gpuAmount)
	}

	oldestPod, err := getOldestPod(podList.Items, node, gpuAmount)
	if err != nil {
		return nil, err
	}
	if oldestPod == nil {
		return nil, fmt.Errorf("cannot get valid pod")
	}

	return oldestPod, nil
}

// findWaitingPod returns the only pod in pods that waits for gpuAmount devices,
// nil if there is none, and an error if there are several.
func findWaitingPod(pods []v1.Pod, node string, gpuAmount int, waiting func(*v1.Pod) bool) (*v1.Pod, error) {
	var current *v1.Pod
	for i := range pods {
		if !waiting(&pods[i]) {
			continue
		}
		pod, err := getOldestPod(pods[i:i+1], node, gpuAmount)
		if err != nil {
			return nil, err
		}
		if pod == nil {
			continue
		}
		if current != nil {
			return nil, fmt.Errorf("ambiguous pending pods %s/%s and %s/%s on node %s: both wait for %d devices",
				current.Namespace, current.Name, pod.Namespace, pod.Name, node, gpuAmount)
		}
		current = pod
	}
	return current, nil
}

// getOldestPod picks the pod kubelet is allocating for. Kubelet does not send
// pod identity, so pods that tie on every ordering key and ask for different
// devices cannot be told apart; that is an error, not a guess.
func getOldestPod(pods []v1.Pod, nodename string, gpuAmount int) (*v1.Pod, error) {
	var oldest *v1.Pod
	var ambiguous *v1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase != v1.PodPending {
			klog.V(3).Infof("GetOldestPod -- Skip non-pending pod: %s, phase: %s", pod.Name, pod.Status.Phase)
			continue
		}
		if pod.Annotations[AssignedNodeAnnotations] != nodename {
			continue
		}
		if phase := pod.Annotations[DeviceBindPhase]; phase == DeviceBindSuccess || phase == DeviceBindFailed {
			continue
		}
		// Kubelet asks per container, so match the next container still waiting for devices.
		deviceCount := nextDeviceCount(pod.Annotations[AssignedIDsToAllocateAnnotations])
		klog.V(3).Infof("GetOldestPod -- Pod name: %s, Kubelet request gpuAmount %d, "+
			"pod request gpuAmount %d", pod.Name, gpuAmount, deviceCount)
		if deviceCount != gpuAmount {
			continue
		}
		switch {
		case oldest == nil, podOrderLess(pod, oldest):
			oldest, ambiguous = pod, nil
		case !podOrderLess(oldest, pod) &&
			pod.Annotations[AssignedIDsToAllocateAnnotations] != oldest.Annotations[AssignedIDsToAllocateAnnotations]:
			ambiguous = pod
		}
	}
	if oldest == nil {
		return nil, nil
	}
	if ambiguous != nil {
		return nil, fmt.Errorf("ambiguous pending pods %s/%s and %s/%s on node %s: same allocation time, different devices",
			oldest.Namespace, oldest.Name, ambiguous.Namespace, ambiguous.Name, nodename)
	}
	klog.Infof("GetOldestPod -- oldest pod %#v, predicate time: %#v", oldest.Name,
		oldest.Annotations[AssignedTimeAnnotations])
	return oldest, nil
}

// nextDeviceCount returns the device count of the first container entry not yet
// allocated. Allocate erases entries in container order, as kubelet requests them.
func nextDeviceCount(annotation string) int {
	for _, s := range strings.Split(annotation, ";") {
		if _, n := DecodeContainerDevices(s); n > 0 {
			return n
		}
	}
	return 0
}

// podOrderLess orders by predicate time, then bind time, oldest first.
func podOrderLess(a, b *v1.Pod) bool {
	if ta, tb := getTimeFromPodAnnotation(a, AssignedTimeAnnotations), getTimeFromPodAnnotation(b, AssignedTimeAnnotations); ta != tb {
		return ta < tb
	}
	return getTimeFromPodAnnotation(a, BindTimeAnnotations) < getTimeFromPodAnnotation(b, BindTimeAnnotations)
}

func getTimeFromPodAnnotation(pod *v1.Pod, key string) uint64 {
	assumeTimeStr, ok := pod.Annotations[key]
	if !ok {
		klog.Warningf("volcano not write %s, pod Name: %s", key, pod.Name)
		return math.MaxUint64
	}
	if len(assumeTimeStr) > PodAnnotationMaxLength {
		klog.Warningf("timestamp fmt invalid, pod Name: %s", pod.Name)
		return math.MaxUint64
	}
	predicateTime, err := strconv.ParseUint(assumeTimeStr, 10, 64)
	if err != nil {
		klog.Errorf("parse timestamp failed, %v", err)
		return math.MaxUint64
	}
	return predicateTime
}

// DecodeNodeDevices skips malformed entries and clamps numeric overflow to int32 bounds.
func DecodeNodeDevices(str string) []*DeviceInfo {
	if !strings.Contains(str, ":") {
		return []*DeviceInfo{}
	}
	tmp := strings.Split(str, ":")
	var retval []*DeviceInfo
	for _, val := range tmp {
		if strings.Contains(val, ",") {
			items := strings.Split(val, ",")
			if len(items) < 5 {
				continue
			}
			count, err := strconv.ParseInt(items[1], 10, 32)
			if err != nil && !errors.Is(err, strconv.ErrRange) {
				continue
			}
			devmem, err := strconv.ParseInt(items[2], 10, 32)
			if err != nil && !errors.Is(err, strconv.ErrRange) {
				continue
			}
			health, err := strconv.ParseBool(items[4])
			if err != nil {
				continue
			}
			i := DeviceInfo{
				Id:     items[0],
				Count:  int32(count),
				Devmem: int32(devmem),
				Type:   items[3],
				Health: health,
			}
			retval = append(retval, &i)
		}
	}
	return retval
}

func EncodeNodeDevices(dlist []*DeviceInfo) string {
	tmp := ""
	for _, val := range dlist {
		tmp += val.Id + "," + strconv.FormatInt(int64(val.Count), 10) + "," + strconv.Itoa(int(val.Devmem)) + "," + val.Type + "," + strconv.FormatBool(val.Health) + "," + val.Mode + ":"
	}
	klog.V(3).Infoln("Encoded node Devices", tmp)
	return tmp
}

func EncodeContainerDevices(cd ContainerDevices) string {
	tmp := ""
	for _, val := range cd {
		tmp += val.UUID + "," + val.Type + "," + strconv.Itoa(int(val.Usedmem)) + "," + strconv.Itoa(int(val.Usedcores)) + ":"
	}
	return tmp
}

func EncodePodDevices(pd PodDevices) string {
	var ss []string
	for _, cd := range pd {
		ss = append(ss, EncodeContainerDevices(cd))
	}
	return strings.Join(ss, ";")
}

// DecodeContainerDevices skips malformed entries but still counts them, so an
// invalid device request cannot match an allocation for fewer devices.
func DecodeContainerDevices(str string) (c ContainerDevices, count int) {
	deviceCount := 0
	if len(str) == 0 {
		return ContainerDevices{}, 0
	}
	cd := strings.Split(str, ":")
	contdev := ContainerDevices{}
	tmpdev := ContainerDevice{}
	if len(str) == 0 {
		return contdev, 0
	}
	for _, val := range cd {
		if strings.Contains(val, ",") {
			// A malformed entry still counts, so the pod cannot match a smaller request.
			deviceCount++
			tmpstr := strings.Split(val, ",")
			if len(tmpstr) < 4 {
				continue
			}
			tmpdev.UUID = tmpstr[0]
			tmpdev.Type = tmpstr[1]
			devmem, err := strconv.ParseInt(tmpstr[2], 10, 32)
			if err != nil {
				continue
			}
			tmpdev.Usedmem = int32(devmem)
			devcores, err := strconv.ParseInt(tmpstr[3], 10, 32)
			if err != nil {
				continue
			}
			tmpdev.Usedcores = int32(devcores)
			contdev = append(contdev, tmpdev)
			klog.V(4).Infoln("val=", val)
		}
	}
	return contdev, deviceCount
}

func DecodePodDevices(str string) (PodDevices, int) {
	klog.V(4).Infoln("DecodePodDevices=", str)
	length := 0
	if len(str) == 0 {
		return PodDevices{}, 0
	}
	var pd PodDevices
	for _, s := range strings.Split(str, ";") {
		cd, count := DecodeContainerDevices(s)
		pd = append(pd, cd)
		length += count
	}
	return pd, length
}

// GetNextDeviceRequest returns the next container that still has devices in the
// allocation annotation. The scheduler writes one entry per container that
// requests vGPU, so entry idx belongs to the idx-th such container.
func GetNextDeviceRequest(dtype string, p v1.Pod) (v1.Container, ContainerDevices, error) {
	pdevices, _ := DecodePodDevices(p.Annotations[AssignedIDsToAllocateAnnotations])
	klog.V(4).Infoln("pdevices=", pdevices, "p.name", p.Name, "annos", p.Annotations)
	ctrs := vgpuContainers(p)
	res := ContainerDevices{}
	for idx, val := range pdevices {
		found := false
		for _, dev := range val {
			if strings.Compare(dtype, dev.Type) == 0 {
				res = append(res, dev)
				found = true
			}
		}
		if found {
			if idx >= len(ctrs) {
				return v1.Container{}, res, fmt.Errorf("device request %d has no vGPU container", idx)
			}
			return ctrs[idx], res, nil
		}
	}
	return v1.Container{}, res, errors.New("device request not found")
}

// vgpuContainers lists the containers the scheduler encodes, those with a
// vGPU number or memory limit.
func vgpuContainers(p v1.Pod) []v1.Container {
	var res []v1.Container
	for _, c := range p.Spec.Containers {
		_, num := c.Resources.Limits[v1.ResourceName(ResourceName)]
		_, mem := c.Resources.Limits[v1.ResourceName(ResourceMem)]
		if num || mem {
			res = append(res, c)
		}
	}
	return res
}

func EraseNextDeviceTypeFromAnnotation(dtype string, p v1.Pod) error {
	pdevices, _ := DecodePodDevices(p.Annotations[AssignedIDsToAllocateAnnotations])
	res := PodDevices{}
	found := false
	for _, val := range pdevices {
		if found {
			res = append(res, val)
			continue
		} else {
			tmp := ContainerDevices{}
			for _, dev := range val {
				if strings.Compare(dtype, dev.Type) == 0 {
					found = true
				} else {
					tmp = append(tmp, dev)
				}
			}
			if !found {
				res = append(res, val)
			} else {
				res = append(res, tmp)
			}
		}
	}
	klog.Infoln("After erase res=", res)
	newAnnos := make(map[string]string)
	newAnnos[AssignedIDsToAllocateAnnotations] = EncodePodDevices(res)
	return PatchPodAnnotations(&p, newAnnos)
}

// PodAllocationTrySuccess confirms allocation using the latest pod annotations.
// A failed refresh leaves the pod's allocation state and node lock unchanged.
// The Volcano scheduler reclaims locks older than five minutes on its next
// LockNode attempt if no later allocation completes and releases the lock.
func PodAllocationTrySuccess(nodeName string, pod *v1.Pod) {
	complete, err := podAllocationComplete(client.GetClient(), pod)
	if err != nil {
		klog.Errorf("cannot confirm allocation for pod %s/%s: %v", pod.Namespace, pod.Name, err)
		return
	}
	if !complete {
		return
	}
	klog.Infoln("AllDevicesAllocateSuccess releasing lock")
	PodAllocationSuccess(nodeName, pod)
}

func podAllocationComplete(kubeClient kubernetes.Interface, pod *v1.Pod) (bool, error) {
	refreshed, err := kubeClient.CoreV1().Pods(pod.Namespace).Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	annos := refreshed.Annotations[AssignedIDsToAllocateAnnotations]
	klog.Infoln("TrySuccess:", annos)
	for _, val := range DevicesToHandle {
		if strings.Contains(annos, val) {
			return false, nil
		}
	}
	return true, nil
}

func PodAllocationSuccess(nodeName string, pod *v1.Pod) {
	newannos := make(map[string]string)
	newannos[DeviceBindPhase] = DeviceBindSuccess
	err := PatchPodAnnotations(pod, newannos)
	if err != nil {
		klog.Errorf("patchPodAnnotations failed:%v", err.Error())
	}
	err = nodelock.ReleaseNodeLock(nodeName, VGPUDeviceName)
	if err != nil {
		klog.Errorf("release lock failed:%v", err.Error())
	}
}

func PodAllocationFailed(nodeName string, pod *v1.Pod) {
	newannos := make(map[string]string)
	newannos[DeviceBindPhase] = DeviceBindFailed
	err := PatchPodAnnotations(pod, newannos)
	if err != nil {
		klog.Errorf("patchPodAnnotations failed:%v", err.Error())
	}
	err = nodelock.ReleaseNodeLock(nodeName, VGPUDeviceName)
	if err != nil {
		klog.Errorf("release lock failed:%v", err.Error())
	}
}

func PatchNodeAnnotations(node *v1.Node, annotations map[string]string) error {
	type patchMetadata struct {
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	type patchPod struct {
		Metadata patchMetadata `json:"metadata"`
	}

	p := patchPod{}
	p.Metadata.Annotations = annotations

	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = client.GetClient().CoreV1().Nodes().
		Patch(context.Background(), node.Name, k8stypes.StrategicMergePatchType, bytes, metav1.PatchOptions{})
	if err != nil {
		klog.Infof("patch pod %v failed, %v", node.Name, err)
	}
	return err
}

func PatchPodAnnotations(pod *v1.Pod, annotations map[string]string) error {
	const (
		maxRetries    = 3
		retryInterval = 500 * time.Millisecond
	)

	type patchMetadata struct {
		Annotations map[string]string `json:"annotations,omitempty"`
	}
	type patchPod struct {
		Metadata patchMetadata `json:"metadata"`
	}

	p := patchPod{}
	p.Metadata.Annotations = annotations

	bytes, err := json.Marshal(p)
	if err != nil {
		return err
	}

	var lastErr error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		_, err = client.GetClient().CoreV1().Pods(pod.Namespace).
			Patch(context.Background(), pod.Name, k8stypes.StrategicMergePatchType, bytes, metav1.PatchOptions{})
		if err != nil {
			lastErr = fmt.Errorf("patch failed: %v", err)
			klog.Warningf("patch pod %s/%s failed (attempt %d/%d): %v", pod.Namespace, pod.Name, attempt, maxRetries, err)
			if attempt < maxRetries {
				time.Sleep(retryInterval)
			}
			continue
		}

		// Patch succeeded, verify annotations consistency
		err = verifyPodAnnotations(pod, annotations)
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("verify failed: %v", err)
		klog.Warningf("verify annotations for pod %s/%s failed (attempt %d/%d): %v", pod.Namespace, pod.Name, attempt, maxRetries, err)
		if attempt < maxRetries {
			time.Sleep(retryInterval)
		}
	}

	klog.Errorf("patch pod %s/%s failed after %d retries: %v", pod.Namespace, pod.Name, maxRetries, lastErr)
	return lastErr
}

// verifyPodAnnotations fetches the updated pod from k8s cluster and verifies annotations match expectations
func verifyPodAnnotations(pod *v1.Pod, annotations map[string]string) error {
	updatedPod, err := client.GetClient().CoreV1().Pods(pod.Namespace).
		Get(context.Background(), pod.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get pod %s/%s failed: %v", pod.Namespace, pod.Name, err)
	}

	for key, expectedVal := range annotations {
		actualVal, exists := updatedPod.Annotations[key]
		if !exists {
			return fmt.Errorf("pod %s/%s annotation %q missing", pod.Namespace, pod.Name, key)
		}
		if actualVal != expectedVal {
			return fmt.Errorf("pod %s/%s annotation %q mismatch, expected=%q, actual=%q",
				pod.Namespace, pod.Name, key, expectedVal, actualVal)
		}
	}

	klog.V(3).Infof("verify annotations: pod %s/%s annotations verified successfully", pod.Namespace, pod.Name)
	return nil
}

// legacyDeviceConfigNamespaces are the namespaces the device ConfigMap has
// always been looked up in, in order, when no namespace is configured.
var legacyDeviceConfigNamespaces = []string{"kube-system", "volcano-system"}

// deviceConfigNamespaces returns the namespaces to search for the device
// ConfigMap: the configured namespace first, then the legacy ones, so
// existing deployments keep working without setting the flag.
func deviceConfigNamespaces(configured string) []string {
	namespaces := make([]string, 0, len(legacyDeviceConfigNamespaces)+1)
	if configured != "" {
		namespaces = append(namespaces, configured)
	}
	for _, ns := range legacyDeviceConfigNamespaces {
		if ns != configured {
			namespaces = append(namespaces, ns)
		}
	}
	return namespaces
}

// deviceConfigLookupTimeout bounds the whole ConfigMap lookup at startup.
const deviceConfigLookupTimeout = 30 * time.Second

// LoadConfigFromCM loads the device configuration from the ConfigMap cmName,
// looking in namespace first (when set) and then in the legacy namespaces.
func LoadConfigFromCM(namespace, cmName string) (*config.Config, error) {
	ctx, cancel := context.WithTimeout(context.Background(), deviceConfigLookupTimeout)
	defer cancel()
	return loadConfigFromCM(ctx, client.GetClient(), deviceConfigNamespaces(namespace), cmName)
}

// loadConfigFromCM tries the namespaces in order and moves on to the next one
// only when the ConfigMap is not found there; any other error is returned as is
// so that a Forbidden or transport error is not hidden by a legacy fallback.
func loadConfigFromCM(ctx context.Context, cs kubernetes.Interface, namespaces []string, cmName string) (*config.Config, error) {
	var cm *v1.ConfigMap
	var err error
	for _, ns := range namespaces {
		cm, err = cs.CoreV1().ConfigMaps(ns).Get(ctx, cmName, metav1.GetOptions{})
		if err == nil {
			break
		}
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}
	if cm == nil {
		return nil, fmt.Errorf("ConfigMap %v not found in namespaces %v", cmName, namespaces)
	}
	data, ok := cm.Data[DeviceConfigurationConfigMapKey]
	if !ok {
		return nil, fmt.Errorf("%v not found in ConfigMap %v", DeviceConfigurationConfigMapKey, cmName)
	}
	var yamlData config.Config
	err = yaml.Unmarshal([]byte(data), &yamlData)
	if err != nil {
		return nil, err
	}
	return &yamlData, nil
}

func LoadConfig(path string) (*config.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var yamlData config.Config
	err = yaml.Unmarshal(data, &yamlData)
	if err != nil {
		return nil, err
	}
	return &yamlData, nil
}

func GetDeviceNums() (int, error) {
	count, ret := config.Nvml().DeviceGetCount()
	if ret != nvml.SUCCESS {
		klog.Error(`nvml get count error ret=`, ret)
		return 0, fmt.Errorf("nvml get count error ret: %s", nvml.ErrorString(ret))
	}
	return count, nil
}

// GetIndexAndTypeFromUUID retrieves the model name and device index for the GPU identified by the given UUID.
func GetIndexAndTypeFromUUID(uuid string) (string, int, error) {
	originuuid := strings.Split(uuid, "[")[0]
	ndev, ret := config.Nvml().DeviceGetHandleByUUID(originuuid)
	if ret != nvml.SUCCESS {
		klog.Error("nvml get handlebyuuid error ret=", ret)
		return "", -1, fmt.Errorf("nvml get handle by uuid %s error ret: %s", originuuid, nvml.ErrorString(ret))
	}
	model, ret := ndev.GetName()
	if ret != nvml.SUCCESS {
		klog.Error("nvml get name error ret=", ret)
		return "", -1, fmt.Errorf("nvml get device name error ret: %s", nvml.ErrorString(ret))
	}
	index, ret := ndev.GetIndex()
	if ret != nvml.SUCCESS {
		klog.Error("nvml get index error ret=", ret)
		return "", -1, fmt.Errorf("nvml get device index error ret: %s", nvml.ErrorString(ret))
	}
	return model, index, nil
}

// GetMigUUIDFromIndex retrieves the MIG device UUID for the specified GPU UUID and MIG device index.
func GetMigUUIDFromIndex(uuid string, idx int) (string, error) {
	originuuid := strings.Split(uuid, "[")[0]
	ndev, ret := config.Nvml().DeviceGetHandleByUUID(originuuid)
	if ret != nvml.SUCCESS {
		klog.Error(`nvml get device uuid error ret=`, ret)
		return "", fmt.Errorf("nvml get device handle by uuid %s error ret: %s", originuuid, nvml.ErrorString(ret))
	}
	migdev, ret := config.Nvml().DeviceGetMigDeviceHandleByIndex(ndev, idx)
	if ret != nvml.SUCCESS {
		klog.Error("nvml get mig dev error ret=", ret, ",idx=", idx, "using nvidia-smi -L for query")
		cmd := exec.Command("nvidia-smi", "-L")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err != nil {
			klog.Errorf("nvidia-smi -L failed with %s: %s\n", err, stderr.String())
			return "", fmt.Errorf("nvidia-smi -L failed with %v: %s", err, stderr.String())
		}
		outStr := stdout.String()
		migUUID, err := GetMigUUIDFromSmiOutput(outStr, originuuid, idx)
		if err != nil {
			return "", err
		}
		return migUUID, nil
	}
	res, ret := migdev.GetUUID()
	if ret != nvml.SUCCESS {
		klog.Error(`nvml get mig uuid error ret=`, ret)
		return "", fmt.Errorf("nvml get mig device uuid error ret: %s", nvml.ErrorString(ret))
	}
	return res, nil
}

// GetMigUUIDFromSmiOutput parses nvidia-smi -L output to find the MIG device UUID for a given GPU UUID and index.
func GetMigUUIDFromSmiOutput(output string, uuid string, idx int) (string, error) {
	migmode := false
	for _, val := range strings.Split(output, "\n") {
		if !strings.Contains(val, "MIG") && strings.Contains(val, uuid) {
			migmode = true
			continue
		}
		if !strings.Contains(val, "MIG") && !strings.Contains(val, uuid) {
			migmode = false
			continue
		}
		if !migmode {
			continue
		}
		klog.Infoln("inspecting", val)
		deviceParts := strings.Split(val, "Device")
		if len(deviceParts) < 2 {
			continue
		}
		colonParts := strings.Split(deviceParts[1], ":")
		if len(colonParts) < 1 {
			continue
		}
		num := strings.TrimSpace(colonParts[0])
		index, err := strconv.Atoi(num)
		if err != nil {
			klog.Errorf("failed to parse MIG device index num=%q: %v", num, err)
			return "", fmt.Errorf("failed to parse MIG device index num=%q: %w", num, err)
		}
		if index == idx {
			parts := strings.Split(val, ":")
			if len(parts) < 3 {
				return "", fmt.Errorf("malformed MIG line %q: missing UUID field", val)
			}
			outputStr := strings.TrimSpace(parts[2])
			outputStr = strings.TrimRight(outputStr, ")")
			if outputStr == "" {
				return "", fmt.Errorf("malformed MIG line %q: empty UUID field", val)
			}
			return outputStr, nil
		}
	}
	return "", fmt.Errorf("MIG device with index %d not found for GPU %s", idx, uuid)
}

// Enhanced ExtractMigTemplatesFromUUID with error handling.
func ExtractMigTemplatesFromUUID(uuid string) (string, int, error) {
	parts := strings.Split(uuid, "[")
	if len(parts) < 2 {
		return "", -1, fmt.Errorf("invalid UUID format: missing '[' delimiter")
	}

	tmp := parts[1]
	parts = strings.Split(tmp, "]")
	if len(parts) < 2 {
		return "", -1, fmt.Errorf("invalid UUID format: missing ']' delimiter")
	}

	tmp = parts[0]
	parts = strings.Split(tmp, "-")
	if len(parts) < 2 {
		return "", -1, fmt.Errorf("invalid UUID format: missing '-' delimiter")
	}

	templateGroupName := strings.TrimSpace(parts[0])
	if len(templateGroupName) == 0 {
		return "", -1, fmt.Errorf("invalid UUID format: missing template group name")
	}

	pos, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", -1, fmt.Errorf("invalid position: %v", err)
	}

	return templateGroupName, pos, nil
}

func LoadNvidiaConfig(c *cli.Context) *config.NvidiaConfig {
	config.PassDeviceSpecs = c.Bool("pass-device-specs")
	config.DeviceSplitCount = c.Uint("device-split-count")
	config.GPUMemoryFactor = c.Uint("gpu-memory-factor")
	config.DeviceCoresScaling = c.Float64("device-cores-scaling")
	configs, err := LoadConfigFromCM(c.String("device-config-namespace"), "volcano-vgpu-device-config")
	if err != nil {
		klog.InfoS("configMap not found", err.Error())
	}
	nvidiaConfig := config.NvidiaConfig{}
	if configs != nil {
		nvidiaConfig = configs.NvidiaConfig
	}
	// Only let CLI flags override the values loaded from the ConfigMap when the
	// user has explicitly set them. Without this guard the per-flag default
	// (e.g. --gpu-memory-factor=1) silently overwrites whatever the operator
	// configured in the ConfigMap, which makes the ConfigMap field useless and
	// is confusing to debug — see e.g.
	// https://github.com/Project-HAMi/volcano-vgpu-device-plugin/issues for
	// the symptom (`Allocatable: volcano.sh/vgpu-memory: 0` on large GPUs
	// because the ConfigMap-supplied factor is silently ignored).
	if c.IsSet("device-split-count") {
		nvidiaConfig.DeviceSplitCount = config.DeviceSplitCount
	}
	if c.IsSet("device-cores-scaling") {
		nvidiaConfig.DeviceCoreScaling = config.DeviceCoresScaling
	}
	if c.IsSet("gpu-memory-factor") {
		nvidiaConfig.GPUMemoryFactor = config.GPUMemoryFactor
	}
	if err := readFromConfigFile(&nvidiaConfig); err != nil {
		klog.InfoS("readFrom device cm error", err.Error())
	}
	// A field the ConfigMap leaves out is zero, and the flag still holds its default.
	if nvidiaConfig.DeviceSplitCount == 0 {
		klog.Warningf("deviceSplitCount is unset or zero; defaulting to %d", config.DeviceSplitCount)
		nvidiaConfig.DeviceSplitCount = config.DeviceSplitCount
	}
	if nvidiaConfig.DeviceCoreScaling == 0 {
		klog.Warningf("deviceCoreScaling is unset or zero; defaulting to %v", config.DeviceCoresScaling)
		nvidiaConfig.DeviceCoreScaling = config.DeviceCoresScaling
	}
	if nvidiaConfig.GPUMemoryFactor == 0 {
		// The factor is a divisor, so an explicit zero flag is not usable either.
		nvidiaConfig.GPUMemoryFactor = max(config.GPUMemoryFactor, 1)
		klog.Warningf("gpuMemoryFactor is unset or zero; defaulting to %d", nvidiaConfig.GPUMemoryFactor)
	}
	klog.Infoln("Loaded config=", nvidiaConfig)
	// Sync the loaded config back to global variables so that
	// register.go and plugin.go can use the correct values
	config.DeviceSplitCount = nvidiaConfig.DeviceSplitCount
	config.DeviceCoresScaling = nvidiaConfig.DeviceCoreScaling
	config.GPUMemoryFactor = nvidiaConfig.GPUMemoryFactor

	ResourceName = nvidiaConfig.ResourceCountName
	ResourceMem = nvidiaConfig.ResourceMemoryName
	ResourceCores = nvidiaConfig.ResourceCoreName
	ResourceMemPercentage = nvidiaConfig.ResourceMemoryPercentageName

	config.SchedulerConfig = nvidiaConfig

	return &nvidiaConfig
}

func readFromConfigFile(sConfig *config.NvidiaConfig) error {
	config.Mode = "hami-core"
	jsonbyte, err := os.ReadFile("/config/config.json")
	if err != nil {
		return err
	}
	var deviceConfigs config.DevicePluginConfigs
	err = json.Unmarshal(jsonbyte, &deviceConfigs)
	if err != nil {
		return err
	}
	klog.Infof("Device Plugin Configs: %v", fmt.Sprintf("%v", deviceConfigs))
	for _, val := range deviceConfigs.Nodeconfig {
		if os.Getenv("NODE_NAME") == val.Name {
			klog.Infof("Reading config from file %s", val.Name)
			if val.Devicememoryscaling > 0 {
				sConfig.DeviceMemoryScaling = val.Devicememoryscaling
			}
			if val.Devicecorescaling > 0 {
				sConfig.DeviceCoreScaling = val.Devicecorescaling
			}
			if val.Devicesplitcount > 0 {
				sConfig.DeviceSplitCount = val.Devicesplitcount
			}
			if val.FilterDevice != nil && (len(val.FilterDevice.UUID) > 0 || len(val.FilterDevice.Index) > 0) {
				config.DevicePluginFilterDevice = val.FilterDevice
			}
			if len(val.OperatingMode) > 0 {
				config.Mode = val.OperatingMode
			}
			klog.Infof("FilterDevice: %v", val.FilterDevice)
		}
	}
	return nil
}

func CheckCDISpecFile(filePath, kind string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("fail to read file: %v", err)
	}
	var spec specs.Spec
	if err := json.Unmarshal(data, &spec); err != nil {
		return fmt.Errorf("fail to parse json: %v", err)
	}
	return checkCDISpec(spec, kind)
}

func checkCDISpec(spec specs.Spec, kind string) error {
	if spec.Kind != kind {
		return fmt.Errorf("kind mismatch. current: %s, expect: %s", spec.Kind, kind)
	}
	for _, device := range spec.Devices {
		if strings.HasPrefix(device.Name, "MIG") {
			if len(device.ContainerEdits.DeviceNodes) == 0 {
				return fmt.Errorf("MIG device %s has no deviceNodes", device.Name)
			}
			containCap := false
			for _, node := range device.ContainerEdits.DeviceNodes {
				if strings.Contains(node.Path, "nvidia-cap") {
					containCap = true
					break
				}
			}
			if !containCap {
				return fmt.Errorf("MIG device %s does not have a corresponding nvidia-cap device", device.Name)
			}
		}
	}
	return nil
}

func CreateSpecFile(outputPath string) error {
	nvidiaCtkPath := "/usrbin/nvidia-ctk"
	if outputPath == "" {
		outputPath = "/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json"
	}
	outputDir := filepath.Dir(outputPath)
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return fmt.Errorf("failed to create output directory %s: %v", outputDir, err)
	}

	args := []string{
		"cdi",
		"generate",
		"--vendor", "k8s.device-plugin.nvidia.com",
		"--output", outputPath,
	}

	cmd := exec.Command(nvidiaCtkPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("failed to generate CDI spec file: %v\ncommand: nvidia-ctk %v\noutput: %s",
			err, args, string(output))
	}

	if _, err := os.Stat(outputPath); err != nil {
		return fmt.Errorf("spec file was not created at %s: %v", outputPath, err)
	}
	return nil
}
