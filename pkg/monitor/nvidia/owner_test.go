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

package nvidia

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"volcano.sh/k8s-device-plugin/pkg/allocation"
)

const testResource = "volcano.sh/vgpu-number"

type ownerFixture struct {
	t       *testing.T
	l       *ContainerLister
	pods    []*corev1.Pod
	devices map[deviceKey]containerRef
	err     error
	onList  func()
	clock   time.Time
}

func newOwnerFixture(t *testing.T) *ownerFixture {
	f := &ownerFixture{t: t, devices: map[deviceKey]containerRef{}, clock: time.Now()}
	f.restartMonitor()
	return f
}

// restartMonitor replaces the lister and keeps the files on disk.
func (f *ownerFixture) restartMonitor() {
	dir := filepath.Join(f.t.TempDir(), "vgpu", "containers")
	if f.l != nil {
		dir = f.l.containerPath
	}
	require.NoError(f.t, os.MkdirAll(dir, 0o755))
	f.l = &ContainerLister{
		containerPath: dir,
		containers:    map[string]*ContainerUsage{},
		listNodePods:  func() ([]*corev1.Pod, error) { return f.pods, nil },
		listDevices: func() (map[deviceKey]containerRef, error) {
			if f.onList != nil {
				f.onList()
			}
			return f.devices, f.err
		},
		now: func() time.Time { return f.clock },
	}
}

func (f *ownerFixture) addPod(name string) {
	f.pods = append(f.pods, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "ns", Name: name, UID: types.UID("uid-" + name),
	}})
}

func (f *ownerFixture) deletePod(name string) {
	for i, p := range f.pods {
		if p.Name == name {
			f.pods = append(f.pods[:i:i], f.pods[i+1:]...)
			return
		}
	}
}

func (f *ownerFixture) assign(deviceID, pod string) {
	f.devices[deviceKey{testResource, deviceID}] = containerRef{"ns", pod, "main"}
}

func (f *ownerFixture) release(deviceID string) {
	delete(f.devices, deviceKey{testResource, deviceID})
}

// legacyDir creates a cache directory without a record, last modified at the clock.
func (f *ownerFixture) legacyDir(name string) string {
	dir := filepath.Join(f.l.containerPath, name)
	require.NoError(f.t, os.MkdirAll(dir, 0o755))
	region := make([]byte, 4096)
	head := (*headerT)(unsafe.Pointer(&region[0]))
	head.initializedFlag = SharedRegionMagicFlag
	head.majorVersion = 1
	require.NoError(f.t, os.WriteFile(filepath.Join(dir, "x.cache"), region, 0o600))
	require.NoError(f.t, os.Chtimes(dir, f.clock, f.clock))
	return name
}

// recordedDir creates a directory the plugin named after guessedPod.
func (f *ownerFixture) recordedDir(guessedPod string, deviceIDs ...string) string {
	name := allocation.NewDirName("uid-"+guessedPod, "main")
	require.NoError(f.t, allocation.Write(f.l.containerPath, name, allocation.Record{
		ResourceName: testResource, DeviceIDs: deviceIDs, CreatedAt: f.clock,
	}))
	return f.legacyDir(name)
}

func (f *ownerFixture) update() { require.NoError(f.t, f.l.Update()) }

// advance runs the monitor loop until d has passed.
func (f *ownerFixture) advance(d time.Duration) {
	for end := f.clock.Add(d); f.clock.Before(end); {
		f.clock = f.clock.Add(time.Minute)
		f.update()
	}
}

func (f *ownerFixture) requireOwner(dir, podUID string) {
	f.t.Helper()
	c := f.l.ListContainers()[dir]
	require.NotNil(f.t, c, "container not loaded")
	require.Equal(f.t, podUID, c.PodUID)
	if podUID != "" {
		require.Equal(f.t, "main", c.ContainerName)
	}
}

// Two pods with equal allocations were matched the wrong way round.
func swapped(t *testing.T) (f *ownerFixture, usedByB, usedByA string) {
	f = newOwnerFixture(t)
	f.addPod("a")
	f.addPod("b")
	usedByB = f.recordedDir("a", "GPU-1-0")
	usedByA = f.recordedDir("b", "GPU-1-1")
	f.assign("GPU-1-0", "b")
	f.assign("GPU-1-1", "a")
	return f, usedByB, usedByA
}

func TestUpdateReportsKubeletOwnerForSwappedDirectories(t *testing.T) {
	f, usedByB, usedByA := swapped(t)
	f.update()
	f.requireOwner(usedByB, "uid-b")
	f.requireOwner(usedByA, "uid-a")
}

func TestUpdateKeepsDirectoryWhenOnlyGuessedPodIsGone(t *testing.T) {
	f, usedByB, _ := swapped(t)
	f.update()
	f.deletePod("a")
	f.release("GPU-1-1")
	f.advance(20 * time.Minute)
	require.DirExists(t, filepath.Join(f.l.containerPath, usedByB))
	f.requireOwner(usedByB, "uid-b")
}

func TestUpdateRemovesDirectoryAndRecordOnceNobodyUsesIt(t *testing.T) {
	f, usedByB, usedByA := swapped(t)
	f.update()
	f.deletePod("a")
	f.deletePod("b")
	f.release("GPU-1-0")
	f.release("GPU-1-1")
	f.advance(4 * time.Minute)
	require.DirExists(t, filepath.Join(f.l.containerPath, usedByB))
	f.advance(3 * time.Minute)
	for _, dir := range []string{usedByB, usedByA} {
		require.NoDirExists(t, filepath.Join(f.l.containerPath, dir))
		rec, err := allocation.Read(f.l.containerPath, dir)
		require.NoError(t, err)
		require.Nil(t, rec)
	}
	require.Empty(t, f.l.ListContainers())
}

func TestUpdateDoesNotReportUnknownOwner(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	dir := f.recordedDir("a", "GPU-1-0")
	f.update()
	f.requireOwner(dir, "")
	f.assign("GPU-1-0", "a")
	f.update()
	f.requireOwner(dir, "uid-a")
}

// The kubelet does not list regular init containers, so a running one looks unowned.
func TestUpdateKeepsUnownedDirectoryWhileNamedPodExists(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	dir := f.recordedDir("a", "GPU-1-0")
	f.advance(20 * time.Minute)
	require.DirExists(t, filepath.Join(f.l.containerPath, dir))
}

func TestUpdateNewestAllocationOwnsReusedDevice(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	old := f.recordedDir("a", "GPU-1-0")
	f.assign("GPU-1-0", "a")
	f.update()
	f.deletePod("a")

	f.clock = f.clock.Add(time.Minute)
	f.addPod("b")
	recent := f.recordedDir("b", "GPU-1-0")
	f.assign("GPU-1-0", "b")
	f.update()
	f.requireOwner(old, "")
	f.requireOwner(recent, "uid-b")
	f.advance(7 * time.Minute)
	require.NoDirExists(t, filepath.Join(f.l.containerPath, old))
	require.DirExists(t, filepath.Join(f.l.containerPath, recent))
}

func TestUpdateKubeletErrorKeepsKnownOwnersAndDirectories(t *testing.T) {
	f, usedByB, _ := swapped(t)
	f.update()
	f.err = errors.New("kubelet restarting")
	f.deletePod("a")
	f.advance(20 * time.Minute)
	f.requireOwner(usedByB, "uid-b")

	f.restartMonitor()
	f.advance(20 * time.Minute)
	require.DirExists(t, filepath.Join(f.l.containerPath, usedByB))
	f.requireOwner(usedByB, "")
	f.err = nil
	f.update()
	f.requireOwner(usedByB, "uid-b")
}

func TestUpdateFallsBackToDirectoryNameWithoutPodResources(t *testing.T) {
	f := newOwnerFixture(t)
	f.err = errPodResourcesUnavailable
	f.addPod("a")
	dir := f.recordedDir("a", "GPU-1-0")
	f.update()
	f.requireOwner(dir, "uid-a")
	f.deletePod("a")
	f.advance(7 * time.Minute)
	require.NoDirExists(t, filepath.Join(f.l.containerPath, dir))
}

// Two series with the same labels would fail the whole scrape.
func TestUpdateReportsOneDirectoryPerContainer(t *testing.T) {
	f := newOwnerFixture(t)
	f.err = errPodResourcesUnavailable
	f.addPod("a")
	old := f.recordedDir("a", "GPU-1-0")
	f.clock = f.clock.Add(time.Second)
	recent := f.recordedDir("a", "GPU-1-1")
	f.update()
	f.requireOwner(old, "")
	f.requireOwner(recent, "uid-a")
}

func TestUpdateDirectoryWithoutRecordUsesItsName(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	dir := f.legacyDir("uid-a_main")
	f.update()
	f.requireOwner(dir, "uid-a")
	f.deletePod("a")
	f.advance(7 * time.Minute)
	require.NoDirExists(t, filepath.Join(f.l.containerPath, dir))
}

// A pod recreated under the same name can be resolved to the old UID for a moment.
func TestUpdateResolvesAgainWhenOwnerDisappears(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	dir := f.recordedDir("x", "GPU-1-0")
	f.assign("GPU-1-0", "a")
	f.update()
	f.requireOwner(dir, "uid-a")
	f.pods[0].UID = "uid-a2"
	f.update()
	f.requireOwner(dir, "uid-a2")
}

func TestUpdateRequiresOneHolderForAllDevices(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	f.addPod("b")
	dir := f.recordedDir("a", "GPU-1-0", "GPU-2-0")
	f.assign("GPU-1-0", "a")
	f.assign("GPU-2-0", "b")
	f.update()
	f.requireOwner(dir, "")
	f.assign("GPU-1-0", "b")
	f.update()
	f.requireOwner(dir, "uid-b")
}

// The new directory appears after Update started, before the kubelet answers.
func TestUpdateSeesDirectoryCreatedBeforeKubeletResponse(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("b")
	old := f.recordedDir("a", "GPU-1-0")
	f.clock = f.clock.Add(time.Second)
	var recent string
	f.onList = func() {
		f.onList = nil
		recent = f.recordedDir("b", "GPU-1-0")
		f.assign("GPU-1-0", "b")
	}
	f.update()
	f.requireOwner(old, "")
	f.requireOwner(recent, "uid-b")
}

func TestUpdateReplacesGuessedOwnerOnceKubeletAnswers(t *testing.T) {
	f, usedByB, usedByA := swapped(t)
	f.err = errPodResourcesUnavailable
	f.update()
	f.requireOwner(usedByB, "uid-a")
	f.err = nil
	f.update()
	f.requireOwner(usedByB, "uid-b")
	f.requireOwner(usedByA, "uid-a")
}

func TestUpdateRetriesUnreadableRecord(t *testing.T) {
	f, usedByB, _ := swapped(t)
	path := filepath.Join(filepath.Dir(f.l.containerPath), "allocations", usedByB+".json")
	valid, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	f.update()
	f.requireOwner(usedByB, "")
	require.NoError(t, os.WriteFile(path, valid, 0o600))
	f.update()
	f.requireOwner(usedByB, "uid-b")
}

// The plugin could not write the record, so nothing tells who uses the directory.
func TestUpdateKeepsNewDirectoryWithoutRecord(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	dir := f.legacyDir(allocation.NewDirName("uid-a", "main"))
	f.update()
	f.requireOwner(dir, "")
	f.deletePod("a")
	f.advance(20 * time.Minute)
	require.DirExists(t, filepath.Join(f.l.containerPath, dir))
}

func TestUpdateKeepsRecordWhenDirectoryCannotBeRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newOwnerFixture(t)
	dir := f.recordedDir("a", "GPU-1-0")
	f.update()
	require.NoError(t, os.Chmod(f.l.containerPath, 0o555))
	t.Cleanup(func() { _ = os.Chmod(f.l.containerPath, 0o755) })
	f.advance(7 * time.Minute)
	require.DirExists(t, filepath.Join(f.l.containerPath, dir))
	rec, err := allocation.Read(f.l.containerPath, dir)
	require.NoError(t, err)
	require.NotNil(t, rec)

	require.NoError(t, os.Chmod(f.l.containerPath, 0o755))
	f.update()
	require.NoDirExists(t, filepath.Join(f.l.containerPath, dir))
}

// Both directories claim pod a: one confirmed by the kubelet, a newer one by name.
func TestUpdatePrefersConfirmedOwnerOverNewerGuess(t *testing.T) {
	f := newOwnerFixture(t)
	f.addPod("a")
	f.addPod("b")
	usedByA := f.recordedDir("b", "GPU-1-0")
	f.assign("GPU-1-0", "a")
	f.update()
	f.requireOwner(usedByA, "uid-a")

	f.clock = f.clock.Add(time.Second)
	guessed := f.recordedDir("a", "GPU-1-1")
	f.err = errPodResourcesUnavailable
	f.deletePod("b")
	f.advance(20 * time.Minute)
	f.requireOwner(usedByA, "uid-a")
	f.requireOwner(guessed, "")
}
