/*
 * Copyright (c) 2019, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sigs.k8s.io/yaml"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	spec "volcano.sh/k8s-device-plugin/api/config/v1"
	"volcano.sh/k8s-device-plugin/pkg/allocation"
	"volcano.sh/k8s-device-plugin/pkg/cdi"
	"volcano.sh/k8s-device-plugin/pkg/config"
	"volcano.sh/k8s-device-plugin/pkg/imex"
	"volcano.sh/k8s-device-plugin/pkg/mpsv3"
	"volcano.sh/k8s-device-plugin/pkg/rm"
	"volcano.sh/k8s-device-plugin/pkg/util"
	"volcano.sh/k8s-device-plugin/pkg/util/client"
	"volcano.sh/k8s-device-plugin/pkg/util/nodelock"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

const (
	deviceListEnvVar                          = "NVIDIA_VISIBLE_DEVICES"
	deviceListAsVolumeMountsHostPath          = "/dev/null"
	deviceListAsVolumeMountsContainerPathRoot = "/var/run/nvidia-container-devices"

	// deviceEntryLimit is how many devices fit in one ListAndWatch response.
	// Kubelet dials the plugin without overriding grpc's
	// defaultClientMaxReceiveMessageSize, so 4MB applies. A memory device entry
	// costs about 66 bytes, which leaves room for ~63500, rounded down here to
	// keep a margin if the ID format grows.
	deviceEntryLimit = 60000
)

// checkDeviceEntries reports a device list too large for kubelet to receive.
// Kubelet drops such a response, so the resource stays at 0 or keeps the value
// from the last accepted one.
func checkDeviceEntries(count int, factor uint) error {
	if count <= deviceEntryLimit {
		return nil
	}
	needed := (factor*uint(count) + deviceEntryLimit - 1) / deviceEntryLimit
	return fmt.Errorf("%d memory devices exceed the %d kubelet can receive, set gpuMemoryFactor to at least %d",
		count, deviceEntryLimit, needed)
}

// nvidiaDevicePlugin implements the Kubernetes device plugin API
type nvidiaDevicePlugin struct {
	pluginapi.UnimplementedDevicePluginServer
	ctx                  context.Context
	rm                   rm.ResourceManager
	config               *spec.Config
	deviceListStrategies spec.DeviceListStrategies

	cdiHandler          cdi.Interface
	cdiAnnotationPrefix string

	socket string
	server *grpc.Server
	health chan *rm.Device
	stop   chan interface{}

	healthMu      sync.Mutex
	healthChanged chan struct{}
	healthDone    chan struct{}

	imexChannels imex.Channels

	mps         mpsOptions
	mpsv3       *mpsv3.Allocator
	mpsv3Cancel context.CancelFunc
	mpsv3WG     sync.WaitGroup

	migCurrent config.MigPartedSpec

	// entryLimitWarning keeps the device count warning to one line per plugin,
	// including when ListAndWatch streams overlap during reconnection.
	entryLimitWarning sync.Once
}

// devicePluginForResource creates a device plugin for the specified resource.
func (o *options) devicePluginForResource(ctx context.Context, resourceManager rm.ResourceManager) (Interface, error) {
	mpsOptions, err := o.getMPSOptions(resourceManager)
	if err != nil {
		return nil, err
	}

	var mpsv3Alloc *mpsv3.Allocator
	if resourceManager.Resource() == spec.ResourceName(util.ResourceName) && config.Mode == mpsv3.OperatingModeMPSV3 {
		policy, pErr := mpsv3.NodeConfigFromEnv()
		if pErr != nil {
			return nil, fmt.Errorf("invalid MPS v3 node config: %w", pErr)
		}
		geom, gErr := mpsv3.GeometryFromEnv()
		if gErr != nil {
			return nil, fmt.Errorf("invalid MPS v3 GPU geometry: %w", gErr)
		}
		if len(geom) == 0 {
			geom, gErr = mpsv3.GeometryFromCUDA()
			if gErr != nil {
				return nil, fmt.Errorf("failed to query MPS v3 GPU geometry from CUDA: %w", gErr)
			}
		}
		mgrOpts := []mpsv3.ManagerOption{mpsv3.WithPolicy(policy)}
		if len(geom) > 0 {
			mgrOpts = append(mgrOpts, mpsv3.WithGeometry(geom))
		}
		mpsv3Alloc = mpsv3.NewAllocator(mpsv3.NewManager(mgrOpts...))
	}

	plugin := nvidiaDevicePlugin{
		ctx:                  ctx,
		rm:                   resourceManager,
		config:               o.config,
		deviceListStrategies: o.deviceListStrategies,

		cdiHandler:          o.cdiHandler,
		cdiAnnotationPrefix: *o.config.Flags.Plugin.CDIAnnotationPrefix,

		imexChannels: o.imexChannels,

		mps:   mpsOptions,
		mpsv3: mpsv3Alloc,

		socket: getPluginSocketPath(resourceManager.Resource()),
		// These will be reinitialized every
		// time the plugin server is restarted.
		server: nil,
		health: nil,
		stop:   nil,
	}
	return &plugin, nil
}

// getPluginSocketPath returns the socket to use for the specified resource.
func getPluginSocketPath(resource spec.ResourceName) string {
	_, name := resource.Split()
	pluginName := "nvidia-" + name
	return filepath.Join(pluginapi.DevicePluginPath, pluginName) + ".sock"
}

func (plugin *nvidiaDevicePlugin) initialize() {
	plugin.healthMu.Lock()
	plugin.server = grpc.NewServer([]grpc.ServerOption{}...)
	plugin.health = make(chan *rm.Device)
	plugin.stop = make(chan interface{})
	plugin.healthChanged = make(chan struct{})
	plugin.healthDone = make(chan struct{})
	plugin.healthMu.Unlock()
	go plugin.watchHealth(plugin.stop, plugin.health, plugin.healthDone)
}

func (plugin *nvidiaDevicePlugin) cleanup() {
	close(plugin.stop)
	<-plugin.healthDone
	plugin.healthMu.Lock()
	defer plugin.healthMu.Unlock()
	plugin.server = nil
	plugin.health = nil
	plugin.stop = nil
}

// Devices returns the full set of devices associated with the plugin.
func (plugin *nvidiaDevicePlugin) Devices() rm.Devices {
	return plugin.rm.Devices()
}

// Start starts the gRPC server, registers the device plugin with the Kubelet,
// and starts the device healthchecks.
func (plugin *nvidiaDevicePlugin) Start(kubeletSocket string) error {
	plugin.initialize()

	deviceNumbers, err := util.GetDeviceNums()
	if err != nil {
		plugin.cleanup()
		return err
	}

	if err := plugin.mps.waitForDaemon(); err != nil {
		plugin.cleanup()
		return fmt.Errorf("error waiting for MPS daemon: %w", err)
	}

	if plugin.mpsv3 != nil && plugin.mpsv3.Manager() != nil {
		nvmlLib := config.Nvml()
		if nvmlLib == nil {
			plugin.cleanup()
			return fmt.Errorf("MPS v3 requires NVML to verify driver version")
		}
		driverVersion, ret := nvmlLib.SystemGetDriverVersion()
		if ret != nvml.SUCCESS {
			plugin.cleanup()
			return fmt.Errorf("failed to query NVIDIA driver version for MPS v3: %v", ret)
		}
		if !plugin.mpsv3.Ready(mpsv3.HostCapabilities{DriverVersion: driverVersion}) {
			plugin.cleanup()
			return fmt.Errorf("MPS v3 requires NVIDIA driver branch r620, got %q", driverVersion)
		}
		livePods, err := listNodePodUIDs(plugin.ctx)
		if err != nil {
			plugin.cleanup()
			return fmt.Errorf("failed to list pods for MPS v3 recovery: %w", err)
		}
		if err := plugin.mpsv3.Manager().Start(plugin.ctx, livePods); err != nil {
			plugin.cleanup()
			return fmt.Errorf("error starting MPS v3 manager: %w", err)
		}
	}

	if err := plugin.Serve(); err != nil {
		klog.Errorf("Could not start device plugin for '%s': %s", plugin.rm.Resource(), err)
		if plugin.mpsv3 != nil && plugin.mpsv3.Manager() != nil {
			plugin.mpsv3.Manager().Close()
		}
		plugin.cleanup()
		return err
	}
	if plugin.mpsv3 != nil && plugin.mpsv3.Manager() != nil {
		reconcileCtx, cancel := context.WithCancel(plugin.ctx)
		plugin.mpsv3Cancel = cancel
		plugin.mpsv3WG.Add(1)
		go plugin.reconcileMPSV3(reconcileCtx)
	}
	klog.Infof("Starting to serve '%s' on %s", plugin.rm.Resource(), plugin.socket)

	err = plugin.Register(kubeletSocket)
	if err != nil {
		klog.Errorf("Could not register device plugin: %s", err)
		return errors.Join(err, plugin.Stop())
	}
	klog.Infof("Registered device plugin for '%s' with Kubelet", plugin.rm.Resource())

	go func(stop <-chan interface{}, health chan<- *rm.Device) {
		err := plugin.rm.CheckHealth(stop, health)
		if err != nil {
			klog.Errorf("Failed to start health check: %v; continuing with health checks disabled", err)
		}
	}(plugin.stop, plugin.health)
	if plugin.rm.Resource() == spec.ResourceName(util.ResourceName) {
		if config.Mode == "mig" {
			cmd := exec.Command("nvidia-mig-parted", "export")
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			if err != nil {
				klog.Fatalf("nvidia-mig-parted failed with %s\n", err)
			}
			outStr := stdout.Bytes()
			if err := yaml.Unmarshal(outStr, &plugin.migCurrent); err != nil {
				klog.Errorf("unmarshal mig config failed: %v", err)
			}
			if err := os.WriteFile("/tmp/migconfig.yaml", outStr, os.ModePerm); err != nil {
				klog.Errorf("write mig config failed: %v", err)
			}
			hamiInitMigConfig, err := plugin.processMigConfigs(plugin.migCurrent.MigConfigs, deviceNumbers)
			if err != nil {
				klog.Infof("no device in node:%v", err)
			}
			plugin.migCurrent.MigConfigs["current"] = hamiInitMigConfig
			klog.Infoln("Mig export", plugin.migCurrent)
		}

		go plugin.WatchAndRegister(plugin.stop)
	}
	return nil
}

// Stop stops the gRPC server.
func (plugin *nvidiaDevicePlugin) Stop() error {
	if plugin == nil || plugin.server == nil {
		return nil
	}
	klog.Infof("Stopping to serve '%s' on %s", plugin.rm.Resource(), plugin.socket)
	plugin.server.Stop()
	if err := os.Remove(plugin.socket); err != nil && !os.IsNotExist(err) {
		return err
	}
	plugin.cleanup()
	if plugin.mpsv3Cancel != nil {
		plugin.mpsv3Cancel()
	}
	plugin.mpsv3WG.Wait()
	if plugin.mpsv3 != nil && plugin.mpsv3.Manager() != nil {
		plugin.mpsv3.Manager().Close()
	}
	return nil
}

func listNodePodUIDs(ctx context.Context) (map[string]bool, error) {
	livePods := make(map[string]bool)
	kubeClient := client.GetClient()
	if kubeClient == nil {
		return livePods, nil
	}
	nodeName := os.Getenv("NODE_NAME")
	listOpts := metav1.ListOptions{}
	if nodeName != "" {
		listOpts.FieldSelector = "spec.nodeName=" + nodeName
	}
	podList, err := kubeClient.CoreV1().Pods("").List(ctx, listOpts)
	if err != nil {
		return nil, err
	}
	for _, p := range podList.Items {
		if p.Status.Phase == v1.PodSucceeded || p.Status.Phase == v1.PodFailed {
			continue
		}
		livePods[string(p.UID)] = true
	}
	return livePods, nil
}

func (plugin *nvidiaDevicePlugin) reconcileMPSV3(ctx context.Context) {
	defer plugin.mpsv3WG.Done()
	for {
		timer := time.NewTimer(30 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		plugin.reconcileMPSV3Once(ctx)
	}
}

func (plugin *nvidiaDevicePlugin) reconcileMPSV3Once(ctx context.Context) {
	snapGen := plugin.mpsv3.Manager().Generation()
	livePods, err := listNodePodUIDs(ctx)
	if err != nil {
		klog.Warningf("MPS v3 reconciliation skipped, failed to list pods: %v", err)
		return
	}
	if err := plugin.mpsv3.Manager().ReconcileSnapshot(ctx, livePods, snapGen); err != nil {
		klog.Warningf("MPS v3 reconciliation error: %v", err)
	}
}

// Serve starts the gRPC server of the device plugin.
func (plugin *nvidiaDevicePlugin) Serve() error {
	_ = os.Remove(plugin.socket)
	sock, err := net.Listen("unix", plugin.socket)
	if err != nil {
		return err
	}

	pluginapi.RegisterDevicePluginServer(plugin.server, plugin)

	go func() {
		lastCrashTime := time.Now()
		restartCount := 0

		for {
			// quite if it has been restarted too often
			// i.e. if server has crashed more than 5 times and it didn't last more than one hour each time
			if restartCount > 5 {
				// quit
				klog.Fatalf("GRPC server for '%s' has repeatedly crashed recently. Quitting", plugin.rm.Resource())
			}

			klog.Infof("Starting GRPC server for '%s'", plugin.rm.Resource())
			err := plugin.server.Serve(sock)
			if err == nil {
				break
			}

			klog.Infof("GRPC server for '%s' crashed with error: %v", plugin.rm.Resource(), err)

			timeSinceLastCrash := time.Since(lastCrashTime).Seconds()
			lastCrashTime = time.Now()
			if timeSinceLastCrash > 3600 {
				// it has been one hour since the last crash.. reset the count
				// to reflect on the frequency
				restartCount = 0
			} else {
				restartCount++
			}
		}
	}()

	// Wait for server to start by launching a blocking connection
	conn, err := plugin.dial(plugin.socket, 5*time.Second)
	if err != nil {
		return err
	}
	_ = conn.Close()

	return nil
}

// Register registers the device plugin for the given resourceName with Kubelet.
func (plugin *nvidiaDevicePlugin) Register(kubeletSocket string) error {
	if kubeletSocket == "" {
		klog.Info("Skipping registration with Kubelet")
		return nil
	}

	conn, err := plugin.dial(kubeletSocket, 5*time.Second)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	client := pluginapi.NewRegistrationClient(conn)
	reqt := &pluginapi.RegisterRequest{
		Version:      pluginapi.Version,
		Endpoint:     path.Base(plugin.socket),
		ResourceName: string(plugin.rm.Resource()),
		Options: &pluginapi.DevicePluginOptions{
			GetPreferredAllocationAvailable: true,
		},
	}

	_, err = client.Register(plugin.ctx, reqt)
	if err != nil {
		return err
	}
	return nil
}

// GetDevicePluginOptions returns the values of the optional settings for this plugin
func (plugin *nvidiaDevicePlugin) GetDevicePluginOptions(context.Context, *pluginapi.Empty) (*pluginapi.DevicePluginOptions, error) {
	options := &pluginapi.DevicePluginOptions{
		GetPreferredAllocationAvailable: true,
	}
	return options, nil
}

// ListAndWatch lists devices and update that list according to the health status
func (plugin *nvidiaDevicePlugin) ListAndWatch(e *pluginapi.Empty, s pluginapi.DevicePlugin_ListAndWatchServer) error {
	plugin.healthMu.Lock()
	stop := plugin.stop
	plugin.healthMu.Unlock()
	devices, changed := plugin.deviceSnapshot()
	if err := s.Send(&pluginapi.ListAndWatchResponse{Devices: plugin.apiDevices(devices)}); err != nil {
		return err
	}
	var mpsTick <-chan time.Time
	if plugin.mpsv3 != nil && plugin.mpsv3.Manager() != nil {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		mpsTick = ticker.C
	}
	lastHealth := deviceHealthMap(devices)
	for {
		select {
		case <-stop:
			return nil
		case <-s.Context().Done():
			return s.Context().Err()
		case <-changed:
			devices, changed = plugin.deviceSnapshot()
			lastHealth = deviceHealthMap(devices)
			if err := s.Send(&pluginapi.ListAndWatchResponse{Devices: plugin.apiDevices(devices)}); err != nil {
				klog.ErrorS(err, "Failed to send device health update", "resource", plugin.rm.Resource())
				return err
			}
		case <-mpsTick:
			devices, changed = plugin.deviceSnapshot()
			nextHealth := deviceHealthMap(devices)
			if !maps.Equal(lastHealth, nextHealth) {
				lastHealth = nextHealth
				if err := s.Send(&pluginapi.ListAndWatchResponse{Devices: plugin.apiDevices(devices)}); err != nil {
					klog.ErrorS(err, "Failed to send MPS v3 device health update", "resource", plugin.rm.Resource())
					return err
				}
			}
		}
	}
}

func deviceHealthMap(devices []*pluginapi.Device) map[string]string {
	m := make(map[string]string, len(devices))
	for _, d := range devices {
		m[d.ID] = d.Health
	}
	return m
}

// GetPreferredAllocation returns the preferred allocation from the set of devices specified in the request
func (plugin *nvidiaDevicePlugin) GetPreferredAllocation(ctx context.Context, r *pluginapi.PreferredAllocationRequest) (*pluginapi.PreferredAllocationResponse, error) {
	response := &pluginapi.PreferredAllocationResponse{}
	return response, nil
}

// Allocate returns a list of devices.
func (plugin *nvidiaDevicePlugin) Allocate(ctx context.Context, reqs *pluginapi.AllocateRequest) (*pluginapi.AllocateResponse, error) {
	if len(reqs.ContainerRequests) > 1 {
		return &pluginapi.AllocateResponse{}, errors.New("multiple Container Requests not supported")
	}
	responses := pluginapi.AllocateResponse{}
	if plugin.rm.Resource() != spec.ResourceName(util.ResourceName) {
		for range reqs.ContainerRequests {
			responses.ContainerResponses = append(responses.ContainerResponses, &pluginapi.ContainerAllocateResponse{})
		}
		return &responses, nil
	}
	nodeName := os.Getenv("NODE_NAME")
	gpuAmount := len(reqs.ContainerRequests[0].DevicesIds)
	current, err := util.GetPendingPod(nodeName, gpuAmount)
	if err != nil {
		if lerr := nodelock.ReleaseNodeLock(nodeName, util.VGPUDeviceName); lerr != nil {
			klog.Errorf("release node lock failed: %v", lerr)
		}
		return &pluginapi.AllocateResponse{}, err
	}
	if current == nil {
		klog.Errorf("no pending pod found on node %s", nodeName)
		if lerr := nodelock.ReleaseNodeLock(nodeName, util.VGPUDeviceName); lerr != nil {
			klog.Errorf("release node lock failed: %v", lerr)
		}
		return &pluginapi.AllocateResponse{}, errors.New("no pending pod found on node")
	}
	klog.V(3).InfoS("Current pending pod.", "UID", current.UID, "pod name", current.Name)

	for idx, req := range reqs.ContainerRequests {
		if strings.Contains(req.DevicesIds[0], "MIG") {
			if plugin.config.Sharing.TimeSlicing.FailRequestsGreaterThanOne && rm.AnnotatedIDs(req.DevicesIds).AnyHasAnnotations() {
				if len(req.DevicesIds) > 1 {
					util.PodAllocationFailed(nodeName, current)
					return nil, fmt.Errorf("request for '%v: %v' too large: maximum request size for shared resources is 1", plugin.rm.Resource(), len(req.DevicesIds))
				}
			}

			for _, id := range req.DevicesIds {
				if !plugin.rm.Devices().Contains(id) {
					util.PodAllocationFailed(nodeName, current)
					return nil, fmt.Errorf("invalid allocation request for '%s': unknown device: %s", plugin.rm.Resource(), id)
				}
			}

			response, err := plugin.getAllocateResponse(req.DevicesIds)
			if err != nil {
				util.PodAllocationFailed(nodeName, current)
				return nil, fmt.Errorf("failed to get allocate response: %v", err)
			}
			responses.ContainerResponses = append(responses.ContainerResponses, response)
		} else {

			currentCtr, devreq, err := util.GetNextDeviceRequest(util.NvidiaGPUDevice, *current)
			klog.V(4).InfoS("Selected Pod deviceAllocateFromAnnotation=", "request", devreq)
			if err != nil {
				klog.Errorln("get device from annotation failed", err.Error())
				util.PodAllocationFailed(nodeName, current)
				return &pluginapi.AllocateResponse{}, err
			}
			if len(devreq) != len(reqs.ContainerRequests[idx].DevicesIds) {
				klog.Errorln("device number not matched", devreq, reqs.ContainerRequests[idx].DevicesIds)
				util.PodAllocationFailed(nodeName, current)
				return &pluginapi.AllocateResponse{}, errors.New("device number not matched")
			}

			deviceStrArray, err := plugin.GetContainerDeviceStrArray(devreq)
			if err != nil {
				klog.Errorln("failed to get container device string array", err.Error())
				util.PodAllocationFailed(nodeName, current)
				return &pluginapi.AllocateResponse{}, err
			}
			response, err := plugin.getAllocateResponse(deviceStrArray)
			if err != nil {
				util.PodAllocationFailed(nodeName, current)
				return nil, fmt.Errorf("failed to get allocate response: %v", err)
			}

			var mpsv3NS string
			var mpsv3Created bool
			if config.Mode == mpsv3.OperatingModeMPSV3 {
				if plugin.mpsv3 == nil {
					util.PodAllocationFailed(nodeName, current)
					return &pluginapi.AllocateResponse{}, errors.New("MPS v3 allocator is not initialized")
				}
				// A pod deleted since the last reconcile still holds its partition and its sharing mode on the GPU.
				plugin.reconcileMPSV3Once(ctx)
				mpsv3NS, mpsv3Created, err = plugin.mpsv3.AllocateWithStatus(ctx, current, currentCtr, devreq, response)
				if err != nil {
					klog.Errorln("MPS v3 allocate failed", err.Error())
					if mpsv3.IsTerminal(err) {
						util.PodAllocationFailed(nodeName, current)
					} else if lerr := nodelock.ReleaseNodeLock(nodeName, util.VGPUDeviceName); lerr != nil {
						klog.Errorf("release node lock failed: %v", lerr)
					}
					return &pluginapi.AllocateResponse{}, err
				}
			} else if config.Mode != "mig" {
				maps.Copy(response.Envs, memoryLimitEnvs(devreq, plugin.rm.Devices(), int32(config.GPUMemoryFactor)))
				response.Envs["CUDA_DEVICE_SM_LIMIT"] = fmt.Sprint(devreq[0].Usedcores)
				response.Envs["CUDA_DEVICE_MEMORY_SHARED_CACHE"] = fmt.Sprintf("/tmp/vgpu/%v.cache", uuid.New().String())

				if config.DeviceCoresScaling > 1 {
					response.Envs["CUDA_OVERSUBSCRIBE"] = "true"
				}
				if config.DisableCoreLimit {
					response.Envs[util.CoreLimitSwitch] = "disable"
				}

				hostHookPath := os.Getenv("HOOK_PATH")
				// current is a guess when several pods are pending, so do not reuse a
				// directory by name, and record the devices the kubelet asked for.
				containersDir := filepath.Join(hostHookPath, "vgpu", "containers")
				cacheDirName := allocation.NewDirName(string(current.UID), currentCtr.Name)
				cacheFileHostDirectory := filepath.Join(containersDir, cacheDirName)
				if err := allocation.Write(containersDir, cacheDirName, allocation.Record{
					ResourceName: string(plugin.rm.Resource()),
					DeviceIDs:    req.DevicesIds,
					CreatedAt:    time.Now(),
				}); err != nil {
					// The workload can run. The monitor keeps the directory and
					// reports no metrics for it.
					klog.Errorf("record allocation of %s failed: %v", cacheFileHostDirectory, err)
				}

				for _, dir := range []string{cacheFileHostDirectory, "/tmp/vgpulock"} {
					if err := os.MkdirAll(dir, 0777); err != nil {
						klog.Errorf("mkdir %s failed: %v", dir, err)
					}
					if err := os.Chmod(dir, 0777); err != nil {
						klog.Errorf("chmod %s failed: %v", dir, err)
					}
				}

				response.Mounts = append(response.Mounts,
					&pluginapi.Mount{ContainerPath: "/usr/local/vgpu/libvgpu.so",
						HostPath: hostHookPath + "/libvgpu.so",
						ReadOnly: true},
					&pluginapi.Mount{ContainerPath: "/tmp/vgpu",
						HostPath: cacheFileHostDirectory,
						ReadOnly: false},
					&pluginapi.Mount{ContainerPath: "/tmp/vgpulock",
						HostPath: "/tmp/vgpulock",
						ReadOnly: false},
				)
				found := false
				for _, val := range currentCtr.Env {
					if strings.Compare(val.Name, "CUDA_DISABLE_CONTROL") == 0 {
						found = true
						break
					}
				}

				if !found && os.Getenv("CUDA_DISABLE_CONTROL_DP") != "" {
					found = true
				}

				if !found {
					response.Mounts = append(response.Mounts, &pluginapi.Mount{ContainerPath: "/etc/ld.so.preload",
						HostPath: hostHookPath + "/ld.so.preload",
						ReadOnly: true},
					)
				}
			}

			if err := util.EraseNextDeviceTypeFromAnnotation(util.NvidiaGPUDevice, *current); err != nil {
				klog.Errorln("Erase annotation failed", err.Error())
				if config.Mode == mpsv3.OperatingModeMPSV3 && mpsv3Created && mpsv3NS != "" {
					if rErr := plugin.mpsv3.Manager().Release(ctx, mpsv3NS); rErr != nil {
						klog.Errorf("Failed to roll back MPS v3 allocation %s after annotation erase error: %v", mpsv3NS, rErr)
					}
				}
				util.PodAllocationFailed(nodeName, current)
				return &pluginapi.AllocateResponse{}, err
			}
			responses.ContainerResponses = append(responses.ContainerResponses, response)
		}
	}
	klog.Infoln("Allocate Response", responses.ContainerResponses)
	util.PodAllocationTrySuccess(nodeName, current)
	return &responses, nil
}

func (plugin *nvidiaDevicePlugin) getAllocateResponse(requestIds []string) (*pluginapi.ContainerAllocateResponse, error) {
	deviceIDs := plugin.uniqueDeviceIDsFromAnnotatedDeviceIDs(requestIds)

	// Create an empty response that will be updated as required below.
	response := &pluginapi.ContainerAllocateResponse{
		Envs: make(map[string]string),
	}
	if plugin.deviceListStrategies.AnyCDIEnabled() {
		responseID := uuid.New().String()
		if err := plugin.updateResponseForCDI(response, responseID, deviceIDs...); err != nil {
			return nil, fmt.Errorf("failed to get allocate response for CDI: %v", err)
		}
	}
	if plugin.mps.enabled {
		plugin.updateResponseForMPS(response)
	}

	if plugin.config.Flags.GDRCopyEnabled != nil && *plugin.config.Flags.GDRCopyEnabled {
		response.Envs["NVIDIA_GDRCOPY"] = "enabled"
	}
	if plugin.config.Flags.GDSEnabled != nil && *plugin.config.Flags.GDSEnabled {
		response.Envs["NVIDIA_GDS"] = "enabled"
	}
	if plugin.config.Flags.MOFEDEnabled != nil && *plugin.config.Flags.MOFEDEnabled {
		response.Envs["NVIDIA_MOFED"] = "enabled"
	}

	// The following modifications are only made if at least one non-CDI device
	// list strategy is selected.
	if plugin.deviceListStrategies.AllCDIEnabled() {
		return response, nil
	}

	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyEnvVar) {
		plugin.updateResponseForDeviceListEnvVar(response, deviceIDs...)
		plugin.updateResponseForImexChannelsEnvVar(response)
	}
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyVolumeMounts) {
		plugin.updateResponseForDeviceMounts(response, deviceIDs...)
	}
	if plugin.config.Flags.Plugin.PassDeviceSpecs != nil && *plugin.config.Flags.Plugin.PassDeviceSpecs {
		response.Devices = append(response.Devices, plugin.apiDeviceSpecs(*plugin.config.Flags.NvidiaDevRoot, requestIds)...)
	}
	return response, nil
}

// updateResponseForMPS ensures that the ContainerAllocate response contains the information required to use MPS.
// This includes per-resource pipe and log directories as well as a global daemon-specific shm
// and assumes that an MPS control daemon has already been started.
func (plugin *nvidiaDevicePlugin) updateResponseForMPS(response *pluginapi.ContainerAllocateResponse) {
	plugin.mps.updateReponse(response)
}

// updateResponseForCDI updates the specified response for the given device IDs.
// This response contains the annotations required to trigger CDI injection in the container engine or nvidia-container-runtime.
func (plugin *nvidiaDevicePlugin) updateResponseForCDI(response *pluginapi.ContainerAllocateResponse, responseID string, deviceIDs ...string) error {
	var devices []string
	for _, id := range deviceIDs {
		devices = append(devices, plugin.cdiHandler.QualifiedName("gpu", id))
	}
	for _, channel := range plugin.imexChannels {
		devices = append(devices, plugin.cdiHandler.QualifiedName("imex-channel", channel.ID))
	}

	devices = append(devices, plugin.cdiHandler.AdditionalDevices()...)

	if len(devices) == 0 {
		return nil
	}

	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDIAnnotations) {
		annotations, err := plugin.getCDIDeviceAnnotations(responseID, devices...)
		if err != nil {
			return err
		}
		response.Annotations = annotations
	}
	if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDICRI) {
		for _, device := range devices {
			cdiDevice := pluginapi.CDIDevice{
				Name: device,
			}
			response.CdiDevices = append(response.CdiDevices, &cdiDevice)
		}
	}

	return nil
}

func (plugin *nvidiaDevicePlugin) getCDIDeviceAnnotations(id string, devices ...string) (map[string]string, error) {
	annotations, err := cdiapi.UpdateAnnotations(map[string]string{}, "nvidia-device-plugin", id, devices)
	if err != nil {
		return nil, fmt.Errorf("failed to add CDI annotations: %v", err)
	}

	if plugin.cdiAnnotationPrefix == spec.DefaultCDIAnnotationPrefix {
		return annotations, nil
	}

	// update annotations if a custom CDI prefix is configured
	updatedAnnotations := make(map[string]string)
	for k, v := range annotations {
		newKey := plugin.cdiAnnotationPrefix + strings.TrimPrefix(k, spec.DefaultCDIAnnotationPrefix)
		updatedAnnotations[newKey] = v
	}

	return updatedAnnotations, nil
}

// PreStartContainer is unimplemented for this plugin
func (plugin *nvidiaDevicePlugin) PreStartContainer(context.Context, *pluginapi.PreStartContainerRequest) (*pluginapi.PreStartContainerResponse, error) {
	return &pluginapi.PreStartContainerResponse{}, nil
}

// dial establishes the gRPC communication with the registered device plugin.
func (plugin *nvidiaDevicePlugin) dial(unixSocketPath string, timeout time.Duration) (*grpc.ClientConn, error) {
	ctx, cancel := context.WithTimeout(plugin.ctx, timeout)
	defer cancel()
	// passthrough keeps the socket path as the address handed to the dialer.
	c, err := grpc.NewClient("passthrough:///"+unixSocketPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		}),
	)
	if err != nil {
		return nil, err
	}

	// NewClient connects lazily; wait for the connection like WithBlock did.
	c.Connect()
	for state := c.GetState(); state != connectivity.Ready; state = c.GetState() {
		if !c.WaitForStateChange(ctx, state) {
			_ = c.Close()
			return nil, ctx.Err()
		}
	}

	return c, nil
}

func (plugin *nvidiaDevicePlugin) uniqueDeviceIDsFromAnnotatedDeviceIDs(ids []string) []string {
	var deviceIDs []string
	if *plugin.config.Flags.Plugin.DeviceIDStrategy == spec.DeviceIDStrategyUUID {
		deviceIDs = rm.AnnotatedIDs(ids).GetIDs()
	}
	if *plugin.config.Flags.Plugin.DeviceIDStrategy == spec.DeviceIDStrategyIndex {
		deviceIDs = plugin.rm.Devices().Subset(ids).GetIndices()
	}
	var uniqueIDs []string
	seen := make(map[string]bool)
	for _, id := range deviceIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		uniqueIDs = append(uniqueIDs, id)
	}
	return uniqueIDs
}

func (plugin *nvidiaDevicePlugin) apiDevices(devs []*pluginapi.Device) []*pluginapi.Device {
	var res []*pluginapi.Device

	if plugin.rm.Resource() == spec.ResourceName(util.ResourceMem) {
		for _, dev := range devs {
			ndev, ret := config.Nvml().DeviceGetHandleByUUID(dev.ID)
			if ret != nvml.SUCCESS {
				fmt.Println("nvml new device by uuid error id=", dev.ID)
				panic(ret)
			}

			memory, ret := config.Nvml().DeviceGetMemoryInfo(ndev)
			if ret != nvml.SUCCESS {
				fmt.Println("failed to get memory info for device id=", dev.ID)
				panic(ret)
			}
			registeredmem := int(memory.Total/(1024*1024)) / int(config.GPUMemoryFactor)
			i := 0
			klog.Infoln("memory=", registeredmem, "id=", dev.ID)
			for i < registeredmem {
				res = append(res, &pluginapi.Device{
					ID:       fmt.Sprintf("%v-memory-%v", dev.ID, i),
					Health:   dev.Health,
					Topology: nil,
				})
				i++
			}
		}
		klog.Infoln("res length=", len(res))
		plugin.entryLimitWarning.Do(func() {
			if err := checkDeviceEntries(len(res), config.GPUMemoryFactor); err != nil {
				klog.Warning(err)
			}
		})
		return res
	} else if plugin.rm.Resource() == spec.ResourceName(util.ResourceCores) {
		for _, dev := range devs {
			coresNum := int(100 * config.DeviceCoresScaling)
			i := 0
			for i < coresNum {
				res = append(res, &pluginapi.Device{
					ID:       fmt.Sprintf("%v-core-%v", dev.ID, i),
					Health:   dev.Health,
					Topology: nil,
				})
				i++
			}
		}
		return res
	}

	for _, dev := range devs {
		for i := uint(0); i < config.DeviceSplitCount; i++ {
			id := fmt.Sprintf("%v-%v", dev.ID, i)
			res = append(res, &pluginapi.Device{
				ID:       id,
				Health:   dev.Health,
				Topology: nil,
			})
		}
	}
	return res
}

// updateResponseForDeviceListEnvVar sets the environment variable for the requested devices.
func (plugin *nvidiaDevicePlugin) updateResponseForDeviceListEnvVar(response *pluginapi.ContainerAllocateResponse, deviceIDs ...string) {
	response.Envs[deviceListEnvVar] = strings.Join(deviceIDs, ",")
}

// updateResponseForImexChannelsEnvVar sets the environment variable for the requested IMEX channels.
func (plugin *nvidiaDevicePlugin) updateResponseForImexChannelsEnvVar(response *pluginapi.ContainerAllocateResponse) {
	var channelIDs []string
	for _, channel := range plugin.imexChannels {
		channelIDs = append(channelIDs, channel.ID)
	}
	if len(channelIDs) > 0 {
		response.Envs[spec.ImexChannelEnvVar] = strings.Join(channelIDs, ",")
	}
}

// updateResponseForDeviceMounts sets the mounts required to request devices if volume mounts are used.
func (plugin *nvidiaDevicePlugin) updateResponseForDeviceMounts(response *pluginapi.ContainerAllocateResponse, deviceIDs ...string) {
	plugin.updateResponseForDeviceListEnvVar(response, deviceListAsVolumeMountsContainerPathRoot)

	for _, id := range deviceIDs {
		mount := &pluginapi.Mount{
			HostPath:      deviceListAsVolumeMountsHostPath,
			ContainerPath: filepath.Join(deviceListAsVolumeMountsContainerPathRoot, id),
		}
		response.Mounts = append(response.Mounts, mount)
	}
	for _, channel := range plugin.imexChannels {
		mount := &pluginapi.Mount{
			HostPath:      deviceListAsVolumeMountsHostPath,
			ContainerPath: filepath.Join(deviceListAsVolumeMountsContainerPathRoot, "imex", channel.ID),
		}
		response.Mounts = append(response.Mounts, mount)
	}
}

func (plugin *nvidiaDevicePlugin) apiDeviceSpecs(devRoot string, ids []string) []*pluginapi.DeviceSpec {
	optional := map[string]bool{
		"/dev/nvidiactl":        true,
		"/dev/nvidia-uvm":       true,
		"/dev/nvidia-uvm-tools": true,
		"/dev/nvidia-modeset":   true,
	}

	paths := plugin.rm.GetDevicePaths(ids)

	var specs []*pluginapi.DeviceSpec
	for _, p := range paths {
		if optional[p] {
			if _, err := os.Stat(p); err != nil {
				continue
			}
		}
		spec := &pluginapi.DeviceSpec{
			ContainerPath: p,
			HostPath:      filepath.Join(devRoot, p),
			Permissions:   "rw",
		}
		specs = append(specs, spec)
	}

	for _, channel := range plugin.imexChannels {
		spec := &pluginapi.DeviceSpec{
			ContainerPath: channel.Path,
			// TODO: The HostPath property for a channel is not the correct value to use here.
			// The `devRoot` there represents the devRoot in the current container when discovering devices
			// and is set to "{{ .*config.Flags.Plugin.ContainerDriverRoot }}/dev".
			// The devRoot in this context is the {{ .config.Flags.NvidiaDevRoot }} and defines the
			// root for device nodes on the host. This is usually / or /run/nvidia/driver when the
			// driver container is used.
			HostPath:    filepath.Join(devRoot, channel.Path),
			Permissions: "rw",
		}
		specs = append(specs, spec)
	}

	return specs
}

// WatchAndRegister keeps the node device annotation current until stop is closed.
func (plugin *nvidiaDevicePlugin) WatchAndRegister(stop <-chan interface{}) {
	klog.Infof("into WatchAndRegister")
	for {
		if len(config.Mode) == 0 {
			klog.V(5).Info("register skipped, waiting for device config to be loaded")
			if !sleepUnlessStopped(stop, time.Second*2) {
				return
			}
			continue
		}
		devices, _ := plugin.deviceSnapshot()
		wait := time.Second * 30
		if err := RegisterInAnnotation(devices); err != nil {
			klog.Errorf("register error, %v", err)
			wait = time.Second * 5
		}
		if !sleepUnlessStopped(stop, wait) {
			return
		}
	}
}

// sleepUnlessStopped waits for d and reports false if stop closed first.
func sleepUnlessStopped(stop <-chan interface{}, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-stop:
		return false
	case <-timer.C:
		// Both channels can be ready; a closed stop must still win.
		select {
		case <-stop:
			return false
		default:
			return true
		}
	}
}

// Helper function to check if a model is in the list of models.
func containsModel(target string, models []string) bool {
	for _, model := range models {
		if strings.Contains(target, model) {
			return true
		}
	}
	return false
}

// Helper function to check if a device index is in the list of devices.
func containsDevice(target int, devices []int32) bool {
	for _, device := range devices {
		if int(device) == target {
			return true
		}
	}
	return false
}

func (plugin *nvidiaDevicePlugin) ApplyMigTemplate() {
	data, err := yaml.Marshal(plugin.migCurrent)
	if err != nil {
		klog.Error("marshal failed", err.Error())
	}
	klog.Infoln("Applying data=", string(data))
	if err := os.WriteFile("/tmp/migconfig.yaml", data, os.ModePerm); err != nil {
		klog.Errorf("write mig config failed: %v", err)
	}
	cmd := exec.Command("nvidia-mig-parted", "apply", "-f", "/tmp/migconfig.yaml")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		klog.Fatalf("nvidia-mig-parted failed with %s\n", err)
	}
	outStr := stdout.String()
	klog.Infoln("Mig apply", outStr)
}

// GetContainerDeviceStrArray converts container devices to device string representations, resolving MIG UUIDs where applicable.
func (plugin *nvidiaDevicePlugin) GetContainerDeviceStrArray(c util.ContainerDevices) ([]string, error) {
	tmp := []string{}
	needsreset := false
	position := 0
	for _, val := range c {
		if !strings.Contains(val.UUID, "[") {
			tmp = append(tmp, val.UUID)
		} else {
			devtype, devindex, err := util.GetIndexAndTypeFromUUID(val.UUID)
			if err != nil {
				return nil, fmt.Errorf("failed to get index and type from UUID %s: %w", val.UUID, err)
			}
			position, needsreset = plugin.GenerateMigTemplate(devtype, devindex, val)
			if position < 0 {
				return nil, fmt.Errorf("failed to generate MIG template for device %s", val.UUID)
			}
			if needsreset {
				plugin.ApplyMigTemplate()
				if plugin.deviceListStrategies.Includes(spec.DeviceListStrategyVolumeMounts) ||
					plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDIAnnotations) ||
					plugin.deviceListStrategies.Includes(spec.DeviceListStrategyCDICRI) {
					klog.V(3).Infoln("generate CDI spec file")
					const (
						maxTryTimes      = 5
						waitTimeInterval = 5 * time.Second
						specFilePath     = "/var/run/cdi/k8s.device-plugin.nvidia.com-gpu.json"
						kind             = "k8s.device-plugin.nvidia.com/gpu"
					)
					for i := 0; i < maxTryTimes; i++ {
						if err := util.CreateSpecFile(specFilePath); err != nil {
							klog.Warningf("failed to create CDI spec file: %v", err)
						} else {
							klog.Infof("createSpecFile ok. file path %s", specFilePath)
						}
						if err := util.CheckCDISpecFile(specFilePath, kind); err != nil {
							klog.Warningf("check CDI spec file failed. %v", err)
							if i == maxTryTimes-1 {
								klog.Fatalf("exceed the max trytime %d", maxTryTimes)
							} else {
								time.Sleep(waitTimeInterval)
								klog.Warningf("try to create CDI spec file again. try times: %d", i)
								continue
							}
						}
						klog.Infof("check CDI spec file ok")
						break
					}
				}
			}
			migUUID, err := util.GetMigUUIDFromIndex(val.UUID, position)
			if err != nil {
				return nil, fmt.Errorf("failed to get MIG UUID from index %d for device %s: %w", position, val.UUID, err)
			}
			tmp = append(tmp, migUUID)
		}
	}
	klog.V(3).Infoln("mig current=", plugin.migCurrent, ":", needsreset, "position=", position, "uuid lists", tmp)
	return tmp, nil
}

// GenerateMigTemplate calculates the MIG template configuration and returns the device position and whether reconfiguration is needed.
func (plugin *nvidiaDevicePlugin) GenerateMigTemplate(devtype string, devindex int, val util.ContainerDevice) (int, bool) {
	needsreset := false
	position := -1 // Initialize to an invalid position

	for _, migTemplate := range config.SchedulerConfig.MigGeometriesList {
		if containsModel(devtype, migTemplate.Models) {
			klog.InfoS("type found", "Type", devtype, "Models", strings.Join(migTemplate.Models, ", "))

			templateGroupName, pos, err := util.ExtractMigTemplatesFromUUID(val.UUID)
			if err != nil {
				klog.ErrorS(err, "failed to extract template index from UUID", "UUID", val.UUID)
				return -1, false
			}

			templateIdx := -1
			for i, migTemplateEntry := range migTemplate.Geometries {
				if migTemplateEntry.Group == templateGroupName {
					templateIdx = i
					break
				}
			}

			if templateIdx < 0 || templateIdx >= len(migTemplate.Geometries) {
				klog.ErrorS(nil, "invalid template index extracted from UUID", "UUID", val.UUID, "Index", templateIdx)
				return -1, false
			}

			position = pos

			v := migTemplate.Geometries[templateIdx].Instances

			for migidx, migpartedDev := range plugin.migCurrent.MigConfigs["current"] {
				if containsDevice(devindex, migpartedDev.Devices) {
					for _, migTemplateEntry := range v {
						currentCount, ok := migpartedDev.MigDevices[migTemplateEntry.Name]
						expectedCount := migTemplateEntry.Count

						if !ok || currentCount != expectedCount {
							needsreset = true
							klog.InfoS("updated mig device count", "Template", v)
						} else {
							klog.InfoS("incremented mig device count", "TemplateName", migTemplateEntry.Name, "Count", currentCount+1)
						}
					}

					if needsreset {
						for k := range plugin.migCurrent.MigConfigs["current"][migidx].MigDevices {
							delete(plugin.migCurrent.MigConfigs["current"][migidx].MigDevices, k)
						}

						for _, migTemplateEntry := range v {
							plugin.migCurrent.MigConfigs["current"][migidx].MigDevices[migTemplateEntry.Name] = migTemplateEntry.Count
							plugin.migCurrent.MigConfigs["current"][migidx].MigEnabled = true
						}
					}
					break
				}
			}
			break
		}
	}

	return position, needsreset
}

// Helper function to deepcopy new mig spec
func deepCopyMigConfig(src config.MigConfigSpec) config.MigConfigSpec {
	dst := src
	if src.Devices != nil {
		dst.Devices = make([]int32, len(src.Devices))
		copy(dst.Devices, src.Devices)
	} else {
		// Marshalling a nil value might result in null
		dst.Devices = make([]int32, 0)
	}

	dst.MigDevices = make(map[string]int32)
	if src.MigDevices != nil {
		for k, v := range src.MigDevices {
			dst.MigDevices[k] = v
		}
	}
	return dst
}

func (plugin *nvidiaDevicePlugin) processMigConfigs(migConfigs map[string]config.MigConfigSpecSlice, deviceCount int) (config.MigConfigSpecSlice, error) {
	if migConfigs == nil {
		return nil, fmt.Errorf("migConfigs cannot be nil")
	}
	if deviceCount <= 0 {
		return nil, fmt.Errorf("deviceCount must be positive")
	}

	transformConfigs := func() (config.MigConfigSpecSlice, error) {
		var result config.MigConfigSpecSlice

		if len(migConfigs["current"]) == 1 && len(migConfigs["current"][0].Devices) == 0 {
			for i := 0; i < deviceCount; i++ {
				config := deepCopyMigConfig(migConfigs["current"][0])
				config.Devices = []int32{int32(i)}
				result = append(result, config)
			}
			return result, nil
		}

		deviceToConfig := make(map[int32]*config.MigConfigSpec)
		for i := range migConfigs["current"] {
			for _, device := range migConfigs["current"][i].Devices {
				deviceToConfig[device] = &migConfigs["current"][i]
			}
		}

		for i := 0; i < deviceCount; i++ {
			deviceIndex := int32(i)
			config, exists := deviceToConfig[deviceIndex]
			if !exists {
				return nil, fmt.Errorf("device %d does not match any MIG configuration", i)
			}
			newConfig := deepCopyMigConfig(*config)
			newConfig.Devices = []int32{deviceIndex}
			result = append(result, newConfig)

		}
		return result, nil
	}

	return transformConfigs()
}
