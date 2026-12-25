//go:build linux && cgo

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

package mpsv3

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdlib.h>
typedef int (*init_fn)(unsigned);
typedef int (*count_fn)(int*);
typedef int (*uuid_fn)(char*, int);
typedef int (*attr_fn)(int*, int, int);
// Device attributes only: never create a CUDA context or launch GPU work.
static int mpsv3_cuda_geometry(char* uuid, int* sms, int* major, int* integrated, int index) {
	void* lib = dlopen("libcuda.so.1", RTLD_NOW | RTLD_LOCAL);
	if (!lib) return -1;
	init_fn init = (init_fn)dlsym(lib, "cuInit");
	count_fn count = (count_fn)dlsym(lib, "cuDeviceGetCount");
	uuid_fn getuuid = (uuid_fn)dlsym(lib, "cuDeviceGetUuid");
	attr_fn attr = (attr_fn)dlsym(lib, "cuDeviceGetAttribute");
	int rc = -2, n = 0;
	if (!init || !count || !getuuid || !attr) goto done;
	if ((rc = init(0)) || (rc = count(&n))) goto done;
	if (index >= n) { rc = -3; goto done; }
	if ((rc = getuuid(uuid, index)) || (rc = attr(sms, 16, index)) ||
		(rc = attr(major, 75, index)) || (rc = attr(integrated, 18, index))) goto done;
done:
	dlclose(lib);
	return rc;
}
*/
import "C"

import "fmt"

// GeometryFromCUDA queries per-GPU MPS v3 SM geometry from libcuda.so.1 using device attributes only.
func GeometryFromCUDA() (map[string]MPSV3Geometry, error) {
	result := make(map[string]MPSV3Geometry)
	for i := 0; ; i++ {
		var uuid [16]C.char
		var sms, major, integrated C.int
		rc := C.mpsv3_cuda_geometry(&uuid[0], &sms, &major, &integrated, C.int(i))
		if rc == -3 {
			break
		}
		if rc != 0 {
			return nil, fmt.Errorf("query CUDA device geometry: code %d", rc)
		}
		raw := make([]byte, 16)
		for j := range raw {
			raw[j] = byte(uuid[j])
		}
		id := fmt.Sprintf("GPU-%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
		chunk := int64(0)
		if major >= 8 {
			chunk = 2
			if major >= 9 && integrated == 0 {
				chunk = 8
			}
		}
		result[id] = MPSV3Geometry{SMs: int64(sms), Chunk: chunk}
	}
	return result, nil
}
