# NVIDIA MPS v3 mode

In `mps-v3` mode the plugin enforces a pod's memory and compute share through an NVIDIA MPS v3 control daemon instead of HAMi-core. It needs NVIDIA driver branch r620 and is off by default.

## Enable

The plugin does not start the daemon. Start one on the node as root in multiuser mode (`-m`), with its pipe directory under the plugin's MPS root. Without `-m` only containers running as root can connect:

```bash
mkdir -p /var/run/hami/mps-v3/pipe
CUDA_MPS_PIPE_DIRECTORY=/var/run/hami/mps-v3/pipe nvidia-cuda-mps-control -p 3 -d -m
```

Set `operatingmode: mps-v3` for the node in `volcano-vgpu-node-config` and install the chart with `mpsv3.enabled=true`. Each container reaches its MPS namespace through a CDI device, so CDI must be enabled in the container runtime.

| Helm value | Meaning |
| --- | --- |
| `mpsv3.root` | Host directory shared with the daemon, default `/var/run/hami/mps-v3` |
| `mpsv3.computeMode` | `namespace-cap` (default) or `server-timeslice` |
| `mpsv3.timeslice` | `default`, `short`, `medium` or `long`, `server-timeslice` only |
| `mpsv3.timesliceYieldLevel` | `1` or `2`, `server-timeslice` only |

## Pods

Pods request `volcano.sh/vgpu-number`, `volcano.sh/vgpu-memory` and `volcano.sh/vgpu-cores` as in the other modes. The memory request becomes the pinned memory limit of the container's MPS namespace. The cores request becomes its active thread percentage in `namespace-cap` mode, or the timeslice percentage of a dedicated MPS server in `server-timeslice` mode, which only limits a pod while others compete for the GPU.

| Annotation | Meaning |
| --- | --- |
| `hami.io/mps-compute-mode` | Has to match the node's compute mode. Defaults to `namespace-cap`, so every pod on a `server-timeslice` node needs it. |
| `hami.io/mps-sm-count` | Gives the pod a static SM partition of this many SMs, `namespace-cap` only. The count has to align with the GPU's SM chunk size, and `volcano.sh/vgpu-cores` has to equal the partition's share rounded up: 20 SMs on an 82 SM GPU is 25. |
| `hami.io/mps-sm-shareable` | `true` lets the partition lend idle SMs. |
| `hami.io/mps-sm-max-chunks` | How far the partition may grow by borrowing, a chunk count or `unlimited`. |

A GPU holds either static SM pods or percentage pods, not both at once. Containers must not set `CUDA_MPS_*` or `NVIDIA_GPU_MEMORY_*` environment variables.

A container with several GPUs gets one memory limit and one compute share for all of them, so a request that resolves to different values per GPU is rejected. Pods that share a GPU but hold different sets of GPUs run on separate MPS servers, which time-slice against each other, so each gets less than its share.

While the daemon is unreachable the node's GPUs are reported unhealthy. A daemon restart drops its servers, so pods that were running on them have to be recreated. Until then they reach the GPU directly: the memory limit still holds, the compute share does not.
