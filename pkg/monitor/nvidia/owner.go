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
	record  *allocation.Record // nil if there is no readable record
	created time.Time
	// owner is empty while the container using the directory is unknown.
	owner containerOwner
	// confirmed is set when the kubelet reported the owner.
	confirmed bool
	// unownedSince is when the kubelet was first seen reporting no owner.
	unownedSince time.Time
}

// namedOwner is the container the plugin guessed.
func (d *cacheDir) namedOwner() containerOwner {
	uid, rest, _ := strings.Cut(d.name, "_")
	container, _, _ := strings.Cut(rest, "_")
	return containerOwner{uid, container}
}

// legacy reports whether a plugin that does not write records made the
// directory. Its name has no allocation suffix.
func (d *cacheDir) legacy() bool {
	return strings.Count(d.name, "_") < 2
}

// removable reports whether no container can be using the directory anymore.
func (d *cacheDir) removable(now time.Time, livePods map[string]bool) bool {
	// Regular init containers are missing from the kubelet's list, so a live
	// named pod keeps the directory even when no owner is found.
	if livePods[d.namedOwner().podUID] {
		return false
	}
	if d.legacy() {
		return now.Sub(d.created) >= unusedDirGracePeriod
	}
	return d.owner == containerOwner{} && !d.unownedSince.IsZero() && now.Sub(d.unownedSince) >= unusedDirGracePeriod
}

// refreshCacheDirs updates l.cacheDirs to match the directories on disk and
// resolves their owners. Only Update calls it, from a single goroutine.
func (l *ContainerLister) refreshCacheDirs(pods []*corev1.Pod, livePods map[string]bool) error {
	if err := l.scanCacheDirs(); err != nil {
		return err
	}
	unresolved := false
	for _, d := range l.cacheDirs {
		if d.legacy() || (d.confirmed && livePods[d.owner.podUID]) {
			continue
		}
		d.owner, d.confirmed = containerOwner{}, false
		unresolved = unresolved || d.record != nil
	}

	var assigned map[deviceKey]containerRef
	var listErr error
	if unresolved {
		assigned, listErr = l.listDevices()
		// The answer can include allocations made since the first scan.
		if err := l.scanCacheDirs(); err != nil {
			return err
		}
	}
	unavailable := errors.Is(listErr, errPodResourcesUnavailable)
	if listErr != nil && !unavailable {
		klog.Errorf("Failed to list pod resources from the kubelet: %v", listErr)
	}
	for _, d := range l.cacheDirs {
		if d.legacy() || d.confirmed || d.record == nil {
			continue
		}
		if unavailable {
			if named := d.namedOwner(); livePods[named.podUID] {
				d.owner = named
			}
		} else if listErr == nil {
			d.owner = resolveOwner(d.record, assigned, pods)
			d.confirmed = d.owner != containerOwner{}
		}
	}
	dropOlderDuplicates(l.cacheDirs)

	for _, d := range l.cacheDirs {
		switch {
		case d.owner != containerOwner{}, d.record == nil, listErr != nil && !unavailable:
			d.unownedSince = time.Time{}
		case d.unownedSince.IsZero():
			d.unownedSince = l.now()
		}
	}
	return nil
}

// scanCacheDirs matches l.cacheDirs to the directories on disk.
func (l *ContainerLister) scanCacheDirs() error {
	entries, err := os.ReadDir(l.containerPath)
	if err != nil {
		return err
	}
	dirs := make(map[string]*cacheDir, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		d := l.cacheDirs[name]
		isNew := d == nil
		if isNew {
			d = &cacheDir{name: name}
		}
		dirs[name] = d
		if d.legacy() {
			d.owner = d.namedOwner()
			// Allocating again under the same name used to renew the directory.
			if info, err := os.Stat(filepath.Join(l.containerPath, name)); err == nil {
				d.created = info.ModTime()
			}
			continue
		}
		if d.record != nil {
			continue
		}
		record, err := allocation.Read(l.containerPath, name)
		if record != nil {
			d.record, d.created = record, record.CreatedAt
		} else if isNew {
			klog.Errorf("No usable allocation record for %s, its owner is unknown: %v", name, err)
		}
	}
	l.cacheDirs = dirs
	return nil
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
// kubelet reuses device IDs, so an old directory can match a new container. An
// owner reported by the kubelet always wins over a guessed one.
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
		better := d.created.After(other.created)
		if d.confirmed != other.confirmed {
			better = d.confirmed
		}
		if better {
			newest[d.owner] = d
			d = other
		}
		d.owner, d.confirmed = containerOwner{}, false
	}
}
