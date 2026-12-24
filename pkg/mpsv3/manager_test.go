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

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type mockDaemonRunner struct {
	mu           sync.Mutex
	commands     [][]string
	servers      []string
	timeslice    string
	yieldLevel   string
	failContains string
	failAll      []string
}

func newMockDaemonRunner() *mockDaemonRunner {
	return &mockDaemonRunner{
		servers:    []string{},
		timeslice:  "default",
		yieldLevel: "1",
	}
}

func (m *mockDaemonRunner) Run(ctx context.Context, args ...string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commands = append(m.commands, args)

	joined := strings.Join(args, " ")
	if m.failContains != "" && strings.Contains(joined, m.failContains) {
		return "", fmt.Errorf("injected error for %s", m.failContains)
	}
	for _, pat := range m.failAll {
		if strings.Contains(joined, pat) {
			return "", fmt.Errorf("injected error for %s", pat)
		}
	}

	if len(args) == 0 {
		return "", nil
	}

	cmd := args[0]
	switch cmd {
	case "compute-policy":
		if len(args) >= 3 && args[1] == "get" && args[2] == "timeslice" {
			return m.timeslice, nil
		}
		if len(args) >= 3 && args[1] == "get" && args[2] == "timeslice-yield-level" {
			return m.yieldLevel, nil
		}
		if len(args) >= 3 && args[1] == "set" {
			for _, arg := range args[2:] {
				if v, ok := strings.CutPrefix(arg, "--timeslice="); ok {
					m.timeslice = v
				}
				if v, ok := strings.CutPrefix(arg, "--timeslice-yield-level="); ok {
					m.yieldLevel = v
				}
			}
			return "", nil
		}
	case "server":
		if len(args) >= 2 {
			sub := args[1]
			switch sub {
			case "list":
				var b strings.Builder
				for _, s := range m.servers {
					b.WriteString(s + "\n")
				}
				return b.String(), nil
			case "create":
				srv := args[2]
				if !slices.Contains(m.servers, srv) {
					m.servers = append(m.servers, srv)
				}
				return "", nil
			case "delete":
				srv := args[2]
				m.servers = slices.DeleteFunc(m.servers, func(v string) bool { return v == srv })
				return "", nil
			case "set":
				return "", nil
			}
		}
	case "namespace":
		if len(args) >= 2 {
			sub := args[1]
			switch sub {
			case "create", "set", "delete":
				return "", nil
			case "get":
				// args: namespace get <ns> <srv> active-thread-percentage
				return "50", nil
			}
		}
	case "sm-partition":
		return "", nil
	}

	return "", nil
}

func TestManagerEnsureAndRelease(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	root := filepath.Join(tmpDir, "mps-v3")
	cdiRoot := filepath.Join(tmpDir, "cdi")

	mock := newMockDaemonRunner()
	mgr := NewManager(
		WithRoot(root),
		WithCDIRoot(cdiRoot),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
		WithGeometry(map[string]MPSV3Geometry{
			"GPU-1": {SMs: 108, Chunk: 2},
		}),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("failed to start manager: %v", err)
	}
	defer mgr.Close()

	alloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-uid-1",
		Container:   "ctr-1",
		GPUs:        []string{"GPU-1"},
		Memory:      4096,
		Percent:     50,
	}
	alloc.Server = alloc.ServerName()
	alloc.Namespace = HashName("ns", alloc.PodUID+"/"+alloc.Container)

	// Phase 1: Ensure allocation
	created, err := mgr.Ensure(ctx, alloc)
	if err != nil {
		t.Fatalf("Ensure failed: %v", err)
	}
	if !created {
		t.Fatalf("expected created to be true")
	}

	// Verify CDI spec was created
	cdiFile := filepath.Join(cdiRoot, "hami-mps-v3-"+alloc.Namespace+".json")
	if _, err := os.Stat(cdiFile); err != nil {
		t.Fatalf("expected CDI file %s to exist: %v", cdiFile, err)
	}

	// Verify state file
	if _, err := os.Stat(filepath.Join(root, "allocations.json")); err != nil {
		t.Fatalf("expected allocations.json to exist: %v", err)
	}

	// Phase 2: Idempotency (re-ensure identical request)
	created2, err := mgr.Ensure(ctx, alloc)
	if err != nil {
		t.Fatalf("second Ensure failed: %v", err)
	}
	if created2 {
		t.Fatalf("expected created to be false for duplicate Ensure")
	}

	// Phase 3: Release allocation
	if err := mgr.Release(ctx, alloc.Namespace); err != nil {
		t.Fatalf("Release failed: %v", err)
	}

	// Verify CDI file removed
	if _, err := os.Stat(cdiFile); !os.IsNotExist(err) {
		t.Fatalf("expected CDI file to be removed after release")
	}
}

func TestManagerStaticSMPartitionEnsure(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	root := filepath.Join(tmpDir, "mps-v3")
	cdiRoot := filepath.Join(tmpDir, "cdi")

	mock := newMockDaemonRunner()
	mgr := NewManager(
		WithRoot(root),
		WithCDIRoot(cdiRoot),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
		WithGeometry(map[string]MPSV3Geometry{
			"GPU-1": {SMs: 108, Chunk: 2},
		}),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("failed to start manager: %v", err)
	}
	defer mgr.Close()

	alloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-uid-2",
		Container:   "ctr-sm",
		GPUs:        []string{"GPU-1"},
		Memory:      8192,
		Percent:     19, // ~20 SMs
		SMCount:     20,
		SMPolicy:    MPSV3SMPolicy{Shareable: true, MaxChunks: "25"},
	}
	alloc.Server = alloc.ServerName()
	alloc.Namespace = HashName("ns", alloc.PodUID+"/"+alloc.Container)

	created, err := mgr.Ensure(ctx, alloc)
	if err != nil {
		t.Fatalf("Ensure failed for static SM: %v", err)
	}
	if !created {
		t.Fatalf("expected created = true")
	}

	// Verify sm-partition create command was issued
	foundSmPart := false
	for _, cmd := range mock.commands {
		if len(cmd) > 1 && cmd[0] == "sm-partition" && cmd[1] == "create" {
			foundSmPart = true
			if !slices.Contains(cmd, "--chunks=10") {
				t.Errorf("expected --chunks=10 in sm-partition command: %v", cmd)
			}
			if !slices.Contains(cmd, "--shareable=true") {
				t.Errorf("expected --shareable=true in sm-partition command: %v", cmd)
			}
			if !slices.Contains(cmd, "--max-chunks=25") {
				t.Errorf("expected --max-chunks=25 in sm-partition command: %v", cmd)
			}
		}
	}
	if !foundSmPart {
		t.Fatalf("sm-partition create command not found in executed commands")
	}
}

func TestManagerSocketPathLimit(t *testing.T) {
	// Create an artificially deep path to trigger the 104-char limit
	longRoot := "/var/run/this/is/a/very/long/nested/path/that/exceeds/the/unix/domain/socket/path/limit/for/mps/v3"
	mgr := NewManager(WithRoot(longRoot))
	mgr.healthy.Store(true)

	alloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-long-uid",
		Container:   "container-long-name",
		GPUs:        []string{"GPU-1"},
		Memory:      1024,
		Percent:     10,
	}
	alloc.Server = alloc.ServerName()
	alloc.Namespace = HashName("ns", alloc.PodUID+"/"+alloc.Container)

	_, err := mgr.Ensure(context.Background(), alloc)
	if err == nil || !strings.Contains(err.Error(), "socket path too long") {
		t.Fatalf("expected socket path too long error, got: %v", err)
	}
}

func TestManagerRollbackOnFailure(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	root := filepath.Join(tmpDir, "mps-v3")
	cdiRoot := filepath.Join(tmpDir, "cdi")

	mock := newMockDaemonRunner()
	mock.failContains = "namespace create"

	mgr := NewManager(
		WithRoot(root),
		WithCDIRoot(cdiRoot),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer mgr.Close()

	alloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-fail",
		Container:   "ctr-fail",
		GPUs:        []string{"GPU-1"},
		Memory:      1024,
		Percent:     50,
	}
	alloc.Server = alloc.ServerName()
	alloc.Namespace = HashName("ns", alloc.PodUID+"/"+alloc.Container)

	_, err = mgr.Ensure(ctx, alloc)
	if err == nil || !strings.Contains(err.Error(), "namespace create") {
		t.Fatalf("expected Ensure to fail with injected namespace create error, got: %v", err)
	}

	// Verify rollback cleaned up in-memory and persisted allocations and removed created server
	if len(mgr.allocations) != 0 {
		t.Errorf("expected 0 allocations after rollback, got %d", len(mgr.allocations))
	}
	if len(mock.servers) != 0 {
		t.Errorf("expected created server to be removed on rollback, got %v", mock.servers)
	}
}

func TestManagerReleasePendingCleanup(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	root := filepath.Join(tmpDir, "mps-v3")
	cdiRoot := filepath.Join(tmpDir, "cdi")

	mock := newMockDaemonRunner()
	mgr := NewManager(
		WithRoot(root),
		WithCDIRoot(cdiRoot),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
	)
	ctx := context.Background()
	_ = mgr.Start(ctx, map[string]bool{})
	defer mgr.Close()

	alloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-rel",
		Container:   "ctr-rel",
		GPUs:        []string{"GPU-1"},
		Memory:      1024,
		Percent:     50,
	}
	alloc.Server = alloc.ServerName()
	alloc.Namespace = HashName("ns", alloc.PodUID+"/"+alloc.Container)

	_, err = mgr.Ensure(ctx, alloc)
	if err != nil {
		t.Fatalf("Ensure failed: %v", err)
	}

	// Inject error on server delete during Release
	mock.failContains = "server delete"
	err = mgr.Release(ctx, alloc.Namespace)
	if err == nil {
		t.Fatalf("expected Release to fail with injected server delete error")
	}

	// Verify allocation was marked CleanupPending = true
	saved, ok := mgr.allocations[alloc.Namespace]
	if !ok || !saved.CleanupPending {
		t.Errorf("expected allocation to remain with CleanupPending=true, got ok=%v, saved=%+v", ok, saved)
	}
}

func TestManagerRecoverTimesliceAndOwnership(t *testing.T) {
	yield := 2
	t.Run("unowned server blocks before compute-policy set", func(t *testing.T) {
		tmpDir := t.TempDir()
		mock := newMockDaemonRunner()
		mock.servers = []string{"srv_foreign"}
		mgr := NewManager(
			WithRoot(filepath.Join(tmpDir, "mps-v3")),
			WithCDIRoot(filepath.Join(tmpDir, "cdi")),
			WithCommandRunner(mock.Run),
			WithPolicy(MPSV3NodeConfig{
				ComputeMode:         ComputeModeServerTimeslice,
				Timeslice:           "short",
				TimesliceYieldLevel: &yield,
			}),
		)
		err := mgr.Start(context.Background(), map[string]bool{})
		if err == nil || !strings.Contains(err.Error(), "unowned MPS server") {
			t.Fatalf("expected unowned server error, got: %v", err)
		}
		for _, cmd := range mock.commands {
			if len(cmd) >= 2 && cmd[0] == "compute-policy" && cmd[1] == "set" {
				t.Fatalf("compute-policy set must not be called when unowned server exists: %v", cmd)
			}
		}
	})

	t.Run("uses flags when differing and skips set when matching", func(t *testing.T) {
		tmpDir := t.TempDir()
		mock := newMockDaemonRunner()
		mgr := NewManager(
			WithRoot(filepath.Join(tmpDir, "mps-v3")),
			WithCDIRoot(filepath.Join(tmpDir, "cdi")),
			WithCommandRunner(mock.Run),
			WithPolicy(MPSV3NodeConfig{
				ComputeMode:         ComputeModeServerTimeslice,
				Timeslice:           "short",
				TimesliceYieldLevel: &yield,
			}),
		)
		if err := mgr.Start(context.Background(), map[string]bool{}); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		defer mgr.Close()

		var sawTimesliceFlag, sawYieldFlag bool
		for _, cmd := range mock.commands {
			if len(cmd) >= 3 && cmd[0] == "compute-policy" && cmd[1] == "set" {
				if slices.Contains(cmd, "--timeslice=short") {
					sawTimesliceFlag = true
				}
				if slices.Contains(cmd, "--timeslice-yield-level=2") {
					sawYieldFlag = true
				}
			}
		}
		if !sawTimesliceFlag || !sawYieldFlag {
			t.Fatalf("expected --timeslice=short and --timeslice-yield-level=2 flags, got commands: %v", mock.commands)
		}

		// Re-run Recover when daemon policy already matches: no set commands should be issued
		mock.commands = nil
		if err := mgr.Recover(context.Background(), map[string]bool{}); err != nil {
			t.Fatalf("second Recover failed: %v", err)
		}
		for _, cmd := range mock.commands {
			if len(cmd) >= 2 && cmd[0] == "compute-policy" && cmd[1] == "set" {
				t.Fatalf("expected no compute-policy set when policy matches, got: %v", cmd)
			}
		}
	})
}

func TestManagerPinnedMemoryLimit(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	mock := newMockDaemonRunner()
	mgr := NewManager(
		WithRoot(filepath.Join(tmpDir, "mps-v3")),
		WithCDIRoot(filepath.Join(tmpDir, "cdi")),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer mgr.Close()

	alloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-mem",
		Container:   "ctr-mem",
		GPUs:        []string{"GPU-1"},
		Memory:      4096,
		Percent:     50,
	}
	alloc.Server = alloc.ServerName()
	alloc.Namespace = HashName("ns", alloc.PodUID+"/"+alloc.Container)

	if _, err := mgr.Ensure(ctx, alloc); err != nil {
		t.Fatalf("Ensure failed: %v", err)
	}

	found := false
	for _, cmd := range mock.commands {
		if len(cmd) >= 2 && cmd[0] == "namespace" && cmd[1] == "set" && slices.Contains(cmd, "--pinned-memory-limit=4096M") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected --pinned-memory-limit=4096M in namespace set commands, got: %v", mock.commands)
	}
}

func TestManagerBlockMixingStaticSMAndPercentage(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	mock := newMockDaemonRunner()
	mgr := NewManager(
		WithRoot(filepath.Join(tmpDir, "mps-v3")),
		WithCDIRoot(filepath.Join(tmpDir, "cdi")),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
		WithGeometry(map[string]MPSV3Geometry{
			"GPU-1": {SMs: 108, Chunk: 2},
		}),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer mgr.Close()

	pctAlloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-pct",
		Container:   "ctr-pct",
		GPUs:        []string{"GPU-1"},
		Memory:      2048,
		Percent:     50,
	}
	pctAlloc.Server = pctAlloc.ServerName()
	pctAlloc.Namespace = HashName("ns", pctAlloc.PodUID+"/"+pctAlloc.Container)
	if _, err := mgr.Ensure(ctx, pctAlloc); err != nil {
		t.Fatalf("Ensure percentage allocation failed: %v", err)
	}

	smAlloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-sm",
		Container:   "ctr-sm",
		GPUs:        []string{"GPU-1"},
		Memory:      2048,
		Percent:     19,
		SMCount:     20,
	}
	smAlloc.Server = smAlloc.ServerName()
	smAlloc.Namespace = HashName("ns", smAlloc.PodUID+"/"+smAlloc.Container)
	_, err = mgr.Ensure(ctx, smAlloc)
	if err == nil || !strings.Contains(err.Error(), "cannot mix static SM and percentage") {
		t.Fatalf("expected error blocking mixing static SM and percentage on same GPU, got: %v", err)
	}
}

func TestManagerRollbackFailureRetainsPendingCleanup(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	root := filepath.Join(tmpDir, "mps-v3")
	mock := newMockDaemonRunner()
	mock.failAll = []string{"namespace set", "namespace delete"}

	mgr := NewManager(
		WithRoot(root),
		WithCDIRoot(filepath.Join(tmpDir, "cdi")),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer mgr.Close()

	alloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-rb-fail",
		Container:   "ctr-rb-fail",
		GPUs:        []string{"GPU-1"},
		Memory:      1024,
		Percent:     50,
	}
	alloc.Server = alloc.ServerName()
	alloc.Namespace = HashName("ns", alloc.PodUID+"/"+alloc.Container)

	if _, err := mgr.Ensure(ctx, alloc); err == nil {
		t.Fatalf("expected Ensure to fail")
	}

	saved, ok := mgr.allocations[alloc.Namespace]
	if !ok || !saved.CleanupPending || saved.Prepared {
		t.Fatalf("expected pending cleanup allocation retained, got ok=%v, saved=%+v", ok, saved)
	}

	// Verify persisted on disk
	mgr2 := NewManager(WithRoot(root))
	if err := mgr2.load(); err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	reloaded, ok := mgr2.allocations[alloc.Namespace]
	if !ok || !reloaded.CleanupPending {
		t.Fatalf("expected persisted CleanupPending=true allocation, got ok=%v, reloaded=%+v", ok, reloaded)
	}
}

func TestManagerReconcileAndPendingMixGuard(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	mock := newMockDaemonRunner()
	mgr := NewManager(
		WithRoot(filepath.Join(tmpDir, "mps-v3")),
		WithCDIRoot(filepath.Join(tmpDir, "cdi")),
		WithCommandRunner(mock.Run),
		WithPolicy(MPSV3NodeConfig{ComputeMode: ComputeModeNamespaceCap}),
		WithGeometry(map[string]MPSV3Geometry{
			"GPU-1": {SMs: 108, Chunk: 2},
		}),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer mgr.Close()

	smAlloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-sm-pending",
		Container:   "ctr-sm",
		GPUs:        []string{"GPU-1"},
		Memory:      2048,
		Percent:     19,
		SMCount:     20,
	}
	smAlloc.Server = smAlloc.ServerName()
	smAlloc.Namespace = HashName("ns", smAlloc.PodUID+"/"+smAlloc.Container)
	if _, err := mgr.Ensure(ctx, smAlloc); err != nil {
		t.Fatalf("Ensure static SM failed: %v", err)
	}

	// Simulate failed Release leaving CleanupPending=true
	mock.failContains = "server delete"
	if err := mgr.Release(ctx, smAlloc.Namespace); err == nil {
		t.Fatalf("expected Release to fail")
	}

	// Percentage allocation on the same GPU must still be blocked while CleanupPending exists
	pctAlloc := Allocation{
		ComputeMode: ComputeModeNamespaceCap,
		PodUID:      "pod-pct-new",
		Container:   "ctr-pct",
		GPUs:        []string{"GPU-1"},
		Memory:      2048,
		Percent:     50,
	}
	pctAlloc.Server = pctAlloc.ServerName()
	pctAlloc.Namespace = HashName("ns", pctAlloc.PodUID+"/"+pctAlloc.Container)
	if _, err := mgr.Ensure(ctx, pctAlloc); err == nil || !strings.Contains(err.Error(), "cannot mix static SM and percentage") {
		t.Fatalf("expected mixing guard to block against CleanupPending allocation, got: %v", err)
	}

	// Once daemon recovers, Reconcile retries CleanupPending even while the pod is still in livePods
	mock.failContains = ""
	if err := mgr.Reconcile(ctx, map[string]bool{smAlloc.PodUID: true}); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}
	if len(mgr.allocations) != 0 {
		t.Fatalf("expected 0 allocations after Reconcile with live pod, got %d", len(mgr.allocations))
	}

	// Verify dead-pod cleanup and snapshot-generation protection
	snapGen := mgr.Generation()
	if _, err := mgr.Ensure(ctx, pctAlloc); err != nil {
		t.Fatalf("Ensure percentage allocation failed: %v", err)
	}
	// Stale snapshot taken before Ensure must NOT release pctAlloc
	if err := mgr.ReconcileSnapshot(ctx, map[string]bool{}, snapGen); err != nil {
		t.Fatalf("ReconcileSnapshot failed: %v", err)
	}
	if len(mgr.allocations) != 1 {
		t.Fatalf("expected allocation committed after snapshot to remain, got %d", len(mgr.allocations))
	}
	// Fresh snapshot with empty livePods must release dead pod
	if err := mgr.Reconcile(ctx, map[string]bool{}); err != nil {
		t.Fatalf("Reconcile dead pod failed: %v", err)
	}
	if len(mgr.allocations) != 0 {
		t.Fatalf("expected 0 allocations after dead-pod Reconcile, got %d", len(mgr.allocations))
	}
}

func TestManagerReconcileTracksDaemonHealth(t *testing.T) {
	// t.TempDir() embeds the test name and overflows the socket path limit.
	tmpDir, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	mock := newMockDaemonRunner()
	mgr := NewManager(
		WithRoot(filepath.Join(tmpDir, "mps-v3")),
		WithCDIRoot(filepath.Join(tmpDir, "cdi")),
		WithCommandRunner(mock.Run),
	)
	ctx := context.Background()
	if err := mgr.Start(ctx, map[string]bool{}); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer mgr.Close()

	a := Allocation{ComputeMode: ComputeModeNamespaceCap, PodUID: "pod-live", Container: "ctr", GPUs: []string{"GPU-1"}, Memory: 1024, Percent: 50}
	a.Server = a.ServerName()
	a.Namespace = HashName("ns", a.PodUID+"/"+a.Container)
	if _, err := mgr.Ensure(ctx, a); err != nil {
		t.Fatalf("Ensure failed: %v", err)
	}
	live := map[string]bool{a.PodUID: true}

	for _, lost := range []string{"compute-policy get", "namespace get"} {
		mock.failContains = lost
		if err := mgr.Reconcile(ctx, live); err == nil || mgr.GPUHealthy("GPU-1") {
			t.Fatalf("%s failing: want reconcile error and unhealthy GPU, got err=%v healthy=%v", lost, err, mgr.GPUHealthy("GPU-1"))
		}
		mock.failContains = ""
		if err := mgr.Reconcile(ctx, live); err != nil || !mgr.GPUHealthy("GPU-1") {
			t.Fatalf("%s restored: want healthy GPU, got err=%v healthy=%v", lost, err, mgr.GPUHealthy("GPU-1"))
		}
	}
}
