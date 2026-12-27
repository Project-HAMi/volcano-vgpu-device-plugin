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

// Package allocation records which kubelet devices back each vGPU cache
// directory, so the monitor can find the container that really uses it.
package allocation

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// Record describes the kubelet Allocate call a cache directory was created for.
type Record struct {
	ResourceName string    `json:"resourceName"`
	DeviceIDs    []string  `json:"deviceIDs"`
	CreatedAt    time.Time `json:"createdAt"`
}

// NewDirName returns a cache directory name that no other allocation uses. The
// pod UID is the plugin's best guess, not proof of ownership.
func NewDirName(podUID, containerName string) string {
	return podUID + "_" + containerName + "_" + uuid.New().String()
}

// recordPath is outside the cache directory because containers can write there.
func recordPath(containersDir, dirName string) string {
	return filepath.Join(filepath.Dir(containersDir), "allocations", dirName+".json")
}

// Write stores the record of a cache directory atomically.
func Write(containersDir, dirName string, r Record) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := recordPath(containersDir, dirName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Read returns nil without an error when the directory has no record.
func Read(containersDir, dirName string) (*Record, error) {
	data, err := os.ReadFile(recordPath(containersDir, dirName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r := &Record{}
	if err := json.Unmarshal(data, r); err != nil {
		return nil, err
	}
	return r, nil
}

// Remove deletes the record of a cache directory, if any.
func Remove(containersDir, dirName string) error {
	err := os.Remove(recordPath(containersDir, dirName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
