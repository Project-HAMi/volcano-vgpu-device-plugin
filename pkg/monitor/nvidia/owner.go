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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	"volcano.sh/k8s-device-plugin/pkg/allocation"
)

// unusedDirGracePeriod is how long a directory stays after its last sign of use.
const unusedDirGracePeriod = 300 * time.Second

type containerOwner struct {
	podUID    string
	container string
}

// cacheDir tracks who uses one vGPU cache directory. The plugin has to guess
// the pod it names a directory after, because the kubelet does not tell it. The
// device IDs in the record are exact, and the kubelet knows who holds them.
type cacheDir struct {
	name    string
	record  *allocation.Record // nil for directories without a readable record
	created time.Time
	// owner is empty while the container using the directory is unknown.
	owner containerOwner
	// unownedSince is when the kubelet was first seen reporting no owner.
	unownedSince time.Time
}

// namedOwner is the container the plugin guessed.
func (d *cacheDir) namedOwner() containerOwner {
	uid, rest, _ := strings.Cut(d.name, "_")
	container, _, _ := strings.Cut(rest, "_")
	return containerOwner{uid, container}
}

// removable reports whether no container can be using the directory anymore.
func (d *cacheDir) removable(now time.Time, livePods map[string]bool) bool {
	// Regular init containers are missing from the kubelet's list, so a live
	// named pod keeps the directory even when no owner is found.
	if livePods[d.namedOwner().podUID] {
		return false
	}
	if d.record == nil {
		return now.Sub(d.created) >= unusedDirGracePeriod
	}
	return d.owner == containerOwner{} && !d.unownedSince.IsZero() && now.Sub(d.unownedSince) >= unusedDirGracePeriod
}

// refreshCacheDirs updates l.cacheDirs to match the directories on disk and
// resolves their owners. Only Update calls it, from a single goroutine.
func (l *ContainerLister) refreshCacheDirs(names []string, pods []*corev1.Pod, livePods map[string]bool) {
	dirs := make(map[string]*cacheDir, len(names))
	unresolved := false
	for _, name := range names {
		d := l.cacheDirs[name]
		if d == nil {
			d = l.newCacheDir(name)
		}
		dirs[name] = d
		if d.record == nil {
			d.owner = d.namedOwner()
			// Allocating again under the same name used to renew the directory.
			if info, err := os.Stat(filepath.Join(l.containerPath, name)); err == nil {
				d.created = info.ModTime()
			}
			continue
		}
		if !livePods[d.owner.podUID] {
			d.owner = containerOwner{}
			unresolved = true
		}
	}
	l.cacheDirs = dirs

	var assigned map[deviceKey]containerRef
	var err error
	if unresolved {
		assigned, err = l.listDevices()
		if err != nil && !errors.Is(err, errPodResourcesUnavailable) {
			klog.Errorf("Failed to list pod resources from the kubelet: %v", err)
		}
	}
	for _, d := range dirs {
		if d.record == nil || d.owner != (containerOwner{}) {
			continue
		}
		switch {
		case err == nil:
			d.owner = resolveOwner(d.record, assigned, pods)
		case errors.Is(err, errPodResourcesUnavailable):
			if named := d.namedOwner(); livePods[named.podUID] {
				d.owner = named
			}
		}
	}
	dropOlderDuplicates(dirs)

	for _, d := range dirs {
		switch {
		case d.owner != containerOwner{}, err != nil && !errors.Is(err, errPodResourcesUnavailable):
			d.unownedSince = time.Time{}
		case d.unownedSince.IsZero():
			d.unownedSince = l.now()
		}
	}
}

func (l *ContainerLister) newCacheDir(name string) *cacheDir {
	d := &cacheDir{name: name}
	record, err := allocation.Read(l.containerPath, name)
	if err != nil {
		klog.Errorf("Failed to read allocation record of %s: %v", name, err)
	}
	if record != nil {
		d.record = record
		d.created = record.CreatedAt
	}
	return d
}

// resolveOwner returns the container that holds all recorded devices.
func resolveOwner(record *allocation.Record, assigned map[deviceKey]containerRef, pods []*corev1.Pod) containerOwner {
	var ref containerRef
	for i, id := range record.DeviceIDs {
		holder, ok := assigned[deviceKey{record.ResourceName, id}]
		if !ok || (i > 0 && holder != ref) {
			return containerOwner{}
		}
		ref = holder
	}
	for _, pod := range pods {
		if pod != nil && pod.Namespace == ref.namespace && pod.Name == ref.pod {
			return containerOwner{string(pod.UID), ref.container}
		}
	}
	return containerOwner{}
}

// dropOlderDuplicates leaves each container only its newest directory. The
// kubelet reuses device IDs, so an old directory can match a new container.
func dropOlderDuplicates(dirs map[string]*cacheDir) {
	newest := map[containerOwner]*cacheDir{}
	for _, d := range dirs {
		if d.owner == (containerOwner{}) {
			continue
		}
		other := newest[d.owner]
		if other == nil {
			newest[d.owner] = d
			continue
		}
		if d.created.After(other.created) {
			newest[d.owner] = d
			d = other
		}
		d.owner = containerOwner{}
	}
}
