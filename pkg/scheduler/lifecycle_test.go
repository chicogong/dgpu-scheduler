package scheduler

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

// waitForCond polls cond until it is true or timeout elapses.
func waitForCond(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cond()
}

func TestEngineActiveState(t *testing.T) {
	eng := NewEngine(newTestManager(t), testLogger(t))
	if eng.IsActive() {
		t.Error("a new engine should start inactive")
	}
	eng.SetActive(true)
	if !eng.IsActive() {
		t.Error("engine should be active after SetActive(true)")
	}
	eng.SetActive(false)
	if eng.IsActive() {
		t.Error("engine should be inactive after SetActive(false)")
	}
}

func TestEngineStartSchedulesOnTick(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 4, "V100")
	setQuotaDirect(sm, 4, 4)
	eng := newActiveEngine(t, sm)
	eng.Start(30*time.Millisecond, time.Hour)
	defer eng.Stop()

	// No explicit TriggerSchedule — the periodic tick must pick the task up.
	sm.AddTask(pendingTask("tick", models.PriorityHigh, 1))
	if !waitForCond(3*time.Second, func() bool {
		tk, _ := sm.GetTask("tick")
		return tk.Status == models.TaskStatusRunning
	}) {
		t.Fatal("engine periodic tick did not schedule the pending task")
	}
}

func TestEngineExpiresAgentsOnTick(t *testing.T) {
	sm := newTestManager(t)
	sm.RegisterAgent("node-1", "node-1:9090", []*models.GPU{
		{ID: "node-1-gpu-0", Model: "V100"},
	})
	// Backdate the heartbeat so the agent is already stale.
	sm.Update(func(st *State) bool {
		st.Agents["node-1"].LastHeartbeat = time.Now().Add(-time.Hour)
		return false
	})

	eng := newActiveEngine(t, sm)
	eng.Start(30*time.Millisecond, 50*time.Millisecond)
	defer eng.Stop()

	if !waitForCond(3*time.Second, func() bool {
		gpus := sm.ListGPUs()
		return len(gpus) == 1 && gpus[0].Status == models.GPUStatusOffline
	}) {
		t.Fatal("engine did not expire the stale agent on tick")
	}
}

func TestRemoveGPU(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 3, "V100")
	if q := sm.GetQuota(); q.TotalGPUs != 3 {
		t.Fatalf("TotalGPUs = %d, want 3", q.TotalGPUs)
	}

	sm.RemoveGPU("node-1-gpu-1")
	if len(sm.ListGPUs()) != 2 {
		t.Errorf("after RemoveGPU: %d GPUs, want 2", len(sm.ListGPUs()))
	}
	if q := sm.GetQuota(); q.TotalGPUs != 2 {
		t.Errorf("after RemoveGPU: TotalGPUs = %d, want 2", q.TotalGPUs)
	}

	// Removing an unknown GPU is a harmless no-op.
	sm.RemoveGPU("nonexistent")
	if len(sm.ListGPUs()) != 2 {
		t.Errorf("RemoveGPU of an unknown id changed the pool")
	}
}

func TestStartPeriodicSnapshot(t *testing.T) {
	dir := t.TempDir()
	sm := NewStateManager(dir, testLogger(t))
	addIdleGPUs(sm, "node-1", 1, "V100")
	sm.StartPeriodicSnapshot(30 * time.Millisecond)

	snapshot := filepath.Join(dir, "state.json")
	if !waitForCond(3*time.Second, func() bool {
		_, err := os.Stat(snapshot)
		return err == nil
	}) {
		t.Fatal("periodic snapshot file was not created")
	}
	sm.Stop() // also writes a final snapshot
}
