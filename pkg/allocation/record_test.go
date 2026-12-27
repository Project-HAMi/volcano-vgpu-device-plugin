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

package allocation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNewDirNameIsUniquePerAllocation(t *testing.T) {
	a, b := NewDirName("uid", "ctr"), NewDirName("uid", "ctr")
	require.NotEqual(t, a, b)
	// Monitors that predate the record read the first two fields.
	require.Equal(t, []string{"uid", "ctr"}, strings.Split(a, "_")[:2])
}

func TestRecordRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vgpu", "containers")
	want := Record{ResourceName: "volcano.sh/vgpu-number", DeviceIDs: []string{"GPU-1-0"}, CreatedAt: time.Unix(10, 5).UTC()}
	require.NoError(t, Write(dir, "uid_ctr_x", want))

	got, err := Read(dir, "uid_ctr_x")
	require.NoError(t, err)
	require.Equal(t, &want, got)

	require.NoError(t, Remove(dir, "uid_ctr_x"))
	got, err = Read(dir, "uid_ctr_x")
	require.NoError(t, err)
	require.Nil(t, got)
	require.NoError(t, Remove(dir, "uid_ctr_x"), "removing twice is not an error")
}

// The cache directory is mounted writable into the container.
func TestRecordIsStoredOutsideCacheDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vgpu", "containers")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "uid_ctr_x"), 0o755))
	require.NoError(t, Write(dir, "uid_ctr_x", Record{DeviceIDs: []string{"GPU-1-0"}}))

	entries, err := os.ReadDir(filepath.Join(dir, "uid_ctr_x"))
	require.NoError(t, err)
	require.Empty(t, entries)
	got, err := Read(dir, "uid_ctr_x")
	require.NoError(t, err)
	require.NotNil(t, got)
}

func TestReadCorruptRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vgpu", "containers")
	require.NoError(t, Write(dir, "uid_ctr_x", Record{}))
	files, err := filepath.Glob(filepath.Join(filepath.Dir(dir), "allocations", "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.NoError(t, os.WriteFile(files[0], []byte("{"), 0o600))
	_, err = Read(dir, "uid_ctr_x")
	require.Error(t, err)
}
