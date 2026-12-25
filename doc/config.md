# Global Config

## Kubernetes API client rate limits

* `KUBE_API_QPS` (`--kube-api-qps` or `kubeAPI.qps` in Helm): Client QPS limit. Must be a positive finite number representable as a float32. Default: `5`.
* `KUBE_API_BURST` (`--kube-api-burst` or `kubeAPI.burst` in Helm): Client burst limit. Must be a positive integer. Default: `10`.

Unset, non-positive, or non-finite values use defaults; invalid numeric values log a warning. Malformed values cause parsing to fail, even if overridden by a flag. Flags override valid environment values. The clientset shares one rate limiter.

## Device Configs: ConfigMap

**Note:**
All the configurations listed below are managed within the `volcano-vgpu-device-config` ConfigMap.
You can update these configurations using the following methods:

1. Directly edit the ConfigMap: If `volcano-vgpu-device-plugin` has already been successfully installed, you can manually update the `volcano-vgpu-device-config` ConfigMap using the `kubectl edit` command to manually update the hami-scheduler-device ConfigMap.

```bash
kubectl edit configmap volcano-vgpu-device-config -n <namespace>
```

After making changes, restart the volcano-vgpu-device-plugin and volcano-scheduler to apply the updated configurations.

By default the device plugin looks for the ConfigMap in the `kube-system` namespace and then in `volcano-system`. To read it from another namespace, set the `--device-config-namespace` flag (or the `DEVICE_CONFIG_NAMESPACE` environment variable) on the device plugin; that namespace is searched first. The Helm chart sets it to its `namespace` value (`--set namespace=...`), which is where the chart creates the ConfigMap. The volcano-scheduler must be pointed at the same ConfigMap through its `deviceshare.KnownGeometriesCMNamespace` plugin argument.

* `nvidia.deviceMemoryScaling`: 
  Float type, by default: 1. The ratio for NVIDIA device memory scaling, can be greater than 1 (enable virtual device memory, experimental feature). For NVIDIA GPU with *M* memory, if we set `nvidia.deviceMemoryScaling` argument to *S*, vGPUs split by this GPU will totally get `S * M` memory in Kubernetes with our device plugin.
* `nvidia.deviceSplitCount`: 
  Integer type, by default: equals 10. Maximum tasks assigned to a simple GPU device.
* `nvidia.migstrategy`: 
  String type, "none" for ignoring MIG features or "mixed" for allocating MIG device by separate resources. Default "none"
* `nvidia.disablecorelimit`: 
  String type, "true" to disable core limit, "false" to enable core limit, default: false
* `nvidia.defaultMem`: 
  Integer type, by default: 0. The default device memory of the current task, in MB. '0' means use 100% device memory.
* `nvidia.defaultCores`: 
  Integer type, by default: equals 0. Percentage of GPU cores reserved for the current task. If assigned to 0, it may fit in any GPU with enough device memory. If assigned to 100, it will use an entire GPU card exclusively.
* `nvidia.defaultGPUNum`: 
  Integer type, by default: equals 1, if configuration value is 0, then the configuration value will not take effect and will be filtered. When a user does not set nvidia.com/gpu this key in pod resource, webhook should check nvidia.com/gpumem、resource-mem-percentage、nvidia.com/gpucores these three keys, anyone a key having value, webhook should add nvidia.com/gpu key and this default value to resources limits map.
* `nvidia.resourceCountName`: 
  String type, vgpu number resource name, default: "volcano.sh/vgpu-number"
* `nvidia.resourceMemoryName`: 
  String type, vgpu memory size resource name, default: "volcano.sh/vgpu-memory"
* `nvidia.resourceMemoryPercentageName`: 
  String type, vgpu memory fraction resource name, default: "volcano.sh/vgpu-memory-percentage" 
* `nvidia.resourceCoreName`: 
  String type, vgpu cores resource name, default: "volcano.sh/vgpu-cores"

## Node Configs

**Note:**
volcano-vgpu-device-plugin allows for per-node configuration of the device plugin behavior, and all these settings are centrally managed within the volcano-vgpu-node-config ConfigMap. You can update them using the following methods:

```bash
kubectl edit configmap volcano-vgpu-node-config -n <namespace>
```

After making changes, restart the volcano-vgpu-device-plugin and volcano-scheduler to apply the updated configurations.

* `name`: the name of the node, the following parameters will only take effect on this node. 
* `operatingmode`: 
String type, `hami-core` for using hami-core for container resource limitation, `mig` for using mig for container resource limitation (only available on MIG-capable GPUs such as A30, A100 or H100, see NVIDIA's MIG user guide for the full list), `mps-v3` for using NVIDIA MPS v3 (see [mps-v3.md](mps-v3.md))
* `devicememoryscaling`:
Integer type, device memory oversubscription on that node
* `devicecorescaling`: 
Integer type, device core oversubscription on that node 
* `devicesplitcount`: Allowed number of tasks sharing a device.
* `filterdevices`: Devices that are not registered to HAMi.
  * `uuid`: UUIDs of devices to ignore
  * `index`: Indexes of devices to ignore.
  * A device is ignored by HAMi if it's in `uuid` or `index` list.
