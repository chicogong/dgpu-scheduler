package scheduler

import (
	"fmt"
	"testing"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

func TestQuotaRecomputedWhenGPUsChange(t *testing.T) {
	sm := newTestManager(t)

	// SetQuota before any GPUs are registered: the quota is zero.
	sm.SetQuota(0.7, 0.3)
	if q := sm.GetQuota(); q.OnlineQuota != 0 || q.BatchQuota != 0 {
		t.Fatalf("quota = %d/%d with no GPUs, want 0/0", q.OnlineQuota, q.BatchQuota)
	}

	// As GPUs register, the quota is recomputed from the retained split.
	addIdleGPUs(sm, "node-1", 10, "V100")
	if q := sm.GetQuota(); q.OnlineQuota != 7 || q.BatchQuota != 3 {
		t.Errorf("quota = %d/%d after 10 GPUs, want 7/3", q.OnlineQuota, q.BatchQuota)
	}
}

func TestReRegisterAgentReplacesGPUs(t *testing.T) {
	sm := newTestManager(t)
	sm.RegisterAgent("node-1", "node-1:9090", []*models.GPU{
		{ID: "node-1-gpu-0", Model: "V100"},
		{ID: "node-1-gpu-1", Model: "V100"},
	})
	if q := sm.GetQuota(); q.TotalGPUs != 2 {
		t.Fatalf("TotalGPUs = %d, want 2", q.TotalGPUs)
	}

	// Re-registration with a different GPU set replaces the old one.
	sm.RegisterAgent("node-1", "node-1:9090", []*models.GPU{
		{ID: "node-1-gpu-0", Model: "V100"},
	})
	if q := sm.GetQuota(); q.TotalGPUs != 1 {
		t.Errorf("TotalGPUs = %d after re-register, want 1", q.TotalGPUs)
	}
	if len(sm.ListGPUs()) != 1 {
		t.Errorf("GPU pool has %d GPUs, want 1", len(sm.ListGPUs()))
	}
}

func TestExportApplyRoundTrip(t *testing.T) {
	src := newTestManager(t)
	addIdleGPUs(src, "node-1", 2, "V100")
	src.SetQuota(0.5, 0.5)
	src.AddTask(pendingTask("t1", models.PriorityHigh, 1))

	data, version, err := src.ExportState()
	if err != nil {
		t.Fatalf("ExportState: %v", err)
	}
	if version == 0 {
		t.Error("expected a non-zero state version")
	}

	dst := newTestManager(t)
	if err := dst.ApplyReplicatedState(data); err != nil {
		t.Fatalf("ApplyReplicatedState: %v", err)
	}
	if len(dst.ListGPUs()) != 2 {
		t.Errorf("replicated %d GPUs, want 2", len(dst.ListGPUs()))
	}
	if _, ok := dst.GetTask("t1"); !ok {
		t.Error("task t1 missing after replication")
	}
	if dst.Version() != version {
		t.Errorf("replicated version = %d, want %d", dst.Version(), version)
	}
}

func TestApplyReplicatedStateIgnoresStaleSnapshot(t *testing.T) {
	dst := newTestManager(t)
	for i := 0; i < 5; i++ {
		dst.AddTask(pendingTask(fmt.Sprintf("t%d", i), models.PriorityLow, 1))
	}
	current := dst.Version()

	// A snapshot from a fresh manager has an older (lower) version.
	stale, _, err := newTestManager(t).ExportState()
	if err != nil {
		t.Fatalf("ExportState: %v", err)
	}
	if err := dst.ApplyReplicatedState(stale); err != nil {
		t.Fatalf("ApplyReplicatedState: %v", err)
	}
	if dst.Version() != current {
		t.Errorf("stale snapshot was applied: version = %d, want %d", dst.Version(), current)
	}
	if len(dst.ListTasks()) != 5 {
		t.Errorf("tasks lost to stale snapshot: have %d, want 5", len(dst.ListTasks()))
	}
}
