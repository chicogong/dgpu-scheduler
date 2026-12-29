package scheduler

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

// --- test helpers ---------------------------------------------------------

func testLogger(t *testing.T) *logger.Logger {
	t.Helper()
	log, err := logger.New(logger.Config{Level: "error", Format: "json", Output: "stderr"})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	return log
}

func newTestManager(t *testing.T) *StateManager {
	t.Helper()
	return NewStateManager(t.TempDir(), testLogger(t))
}

func newActiveEngine(t *testing.T, sm *StateManager) *Engine {
	t.Helper()
	e := NewEngine(sm, testLogger(t))
	e.SetActive(true)
	return e
}

func addIdleGPUs(sm *StateManager, node string, count int, model string) {
	for i := 0; i < count; i++ {
		sm.AddGPU(&models.GPU{
			ID:          fmt.Sprintf("%s-gpu-%d", node, i),
			NodeID:      node,
			DeviceIndex: i,
			Model:       model,
			Memory:      16000,
			Status:      models.GPUStatusIdle,
		})
	}
}

func pendingTask(id string, p models.Priority, gpuCount int) *models.Task {
	return &models.Task{
		ID:        id,
		Priority:  p,
		GPUCount:  gpuCount,
		Command:   "run",
		Status:    models.TaskStatusPending,
		CreatedAt: time.Now(),
	}
}

// setQuotaDirect overrides the computed quota so tests can isolate GPU
// availability from the percentage split.
func setQuotaDirect(sm *StateManager, online, batch int) {
	sm.Update(func(st *State) bool {
		st.Quota.OnlineQuota = online
		st.Quota.BatchQuota = batch
		return true
	})
}

func queueLen(sm *StateManager) (high, low int) {
	sm.Read(func(st *State) {
		high, low = len(st.HighPriorityQueue), len(st.LowPriorityQueue)
	})
	return
}

// --- pure-function tests --------------------------------------------------

func TestHasQuota(t *testing.T) {
	tests := []struct {
		name     string
		quota    *models.Quota
		priority models.Priority
		count    int
		want     bool
	}{
		{"online fits", &models.Quota{OnlineQuota: 70, OnlineUsed: 50}, models.PriorityHigh, 10, true},
		{"online exact", &models.Quota{OnlineQuota: 70, OnlineUsed: 60}, models.PriorityHigh, 10, true},
		{"online over", &models.Quota{OnlineQuota: 70, OnlineUsed: 60}, models.PriorityHigh, 11, false},
		{"batch fits", &models.Quota{BatchQuota: 30, BatchUsed: 10}, models.PriorityLow, 10, true},
		{"batch over", &models.Quota{BatchQuota: 30, BatchUsed: 25}, models.PriorityLow, 10, false},
		{"unknown priority", &models.Quota{OnlineQuota: 70}, models.Priority("weird"), 1, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hasQuota(tt.quota, tt.priority, tt.count); got != tt.want {
				t.Errorf("hasQuota() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPickIdleGPUs(t *testing.T) {
	v100, a100 := "V100", "A100"
	gpus := map[string]*models.GPU{
		"g0": {ID: "g0", Model: v100, Status: models.GPUStatusIdle},
		"g1": {ID: "g1", Model: v100, Status: models.GPUStatusIdle},
		"g2": {ID: "g2", Model: a100, Status: models.GPUStatusIdle},
		"g3": {ID: "g3", Model: v100, Status: models.GPUStatusBusy},
	}

	if got := pickIdleGPUs(gpus, nil, 3); len(got) != 3 {
		t.Errorf("want 3 idle GPUs, got %d", len(got))
	}
	if got := pickIdleGPUs(gpus, nil, 4); got != nil {
		t.Errorf("want nil (only 3 idle), got %d", len(got))
	}
	if got := pickIdleGPUs(gpus, &a100, 1); len(got) != 1 || got[0].ID != "g2" {
		t.Errorf("model filter failed: %+v", got)
	}
	if got := pickIdleGPUs(gpus, &a100, 2); got != nil {
		t.Errorf("want nil (only 1 A100 idle)")
	}
	if got := pickIdleGPUs(gpus, nil, 0); got != nil {
		t.Errorf("want nil for zero count")
	}
}

// --- scheduling tests -----------------------------------------------------

func TestSchedulingCycleAllocatesAndClearsQueue(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 10, "V100")
	setQuotaDirect(sm, 7, 3)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("t1", models.PriorityHigh, 2))
	eng.runSchedulingCycle()

	got, ok := sm.GetTask("t1")
	if !ok {
		t.Fatal("task t1 not found")
	}
	if got.Status != models.TaskStatusRunning {
		t.Errorf("status = %s, want running", got.Status)
	}
	if len(got.AssignedGPUs) != 2 {
		t.Errorf("assigned %d GPUs, want 2", len(got.AssignedGPUs))
	}
	if high, _ := queueLen(sm); high != 0 {
		t.Errorf("scheduled task left in queue (len %d)", high)
	}
	if q := sm.GetQuota(); q.OnlineUsed != 2 {
		t.Errorf("OnlineUsed = %d, want 2", q.OnlineUsed)
	}
}

func TestSchedulingRespectsQuota(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 10, "V100")
	setQuotaDirect(sm, 2, 0) // only 2 online GPUs allowed
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("fits", models.PriorityHigh, 2))
	sm.AddTask(pendingTask("over", models.PriorityHigh, 1))
	eng.runSchedulingCycle()

	if got, _ := sm.GetTask("fits"); got.Status != models.TaskStatusRunning {
		t.Errorf("fits status = %s, want running", got.Status)
	}
	if got, _ := sm.GetTask("over"); got.Status != models.TaskStatusPending {
		t.Errorf("over status = %s, want pending (quota exhausted)", got.Status)
	}
}

func TestSchedulingHighPriorityFirst(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 2, "V100") // contended: only 2 GPUs
	setQuotaDirect(sm, 100, 100)         // quota is not the constraint
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("low", models.PriorityLow, 2))
	sm.AddTask(pendingTask("high", models.PriorityHigh, 2))
	eng.runSchedulingCycle()

	if got, _ := sm.GetTask("high"); got.Status != models.TaskStatusRunning {
		t.Errorf("high status = %s, want running", got.Status)
	}
	if got, _ := sm.GetTask("low"); got.Status != models.TaskStatusPending {
		t.Errorf("low status = %s, want pending (high took the GPUs)", got.Status)
	}
}

func TestReleaseTaskFreesResourcesAndIsIdempotent(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 4, "V100")
	setQuotaDirect(sm, 4, 0)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("t1", models.PriorityHigh, 2))
	eng.runSchedulingCycle()

	if err := eng.ReleaseTask("t1", models.TaskStatusSuccess, nil); err != nil {
		t.Fatalf("ReleaseTask: %v", err)
	}
	got, _ := sm.GetTask("t1")
	if got.Status != models.TaskStatusSuccess {
		t.Errorf("status = %s, want success", got.Status)
	}
	if q := sm.GetQuota(); q.OnlineUsed != 0 {
		t.Errorf("OnlineUsed = %d, want 0 after release", q.OnlineUsed)
	}
	for _, g := range sm.ListGPUs() {
		if g.Status != models.GPUStatusIdle {
			t.Errorf("GPU %s = %s, want idle", g.ID, g.Status)
		}
	}

	// Releasing again must not double-decrement the quota.
	if err := eng.ReleaseTask("t1", models.TaskStatusSuccess, nil); err != nil {
		t.Fatalf("second ReleaseTask: %v", err)
	}
	if q := sm.GetQuota(); q.OnlineUsed != 0 {
		t.Errorf("OnlineUsed = %d after double release, want 0", q.OnlineUsed)
	}

	if err := eng.ReleaseTask("missing", models.TaskStatusSuccess, nil); err == nil {
		t.Error("ReleaseTask of unknown task should error")
	}
}

func TestInactiveEngineDoesNotSchedule(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 4, "V100")
	setQuotaDirect(sm, 4, 4)
	eng := NewEngine(sm, testLogger(t)) // not active

	sm.AddTask(pendingTask("t1", models.PriorityHigh, 1))
	eng.runSchedulingCycle()

	if got, _ := sm.GetTask("t1"); got.Status != models.TaskStatusPending {
		t.Errorf("status = %s, want pending (engine inactive)", got.Status)
	}
}

// --- cancellation ---------------------------------------------------------

func TestCancelTask(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 4, "V100")
	setQuotaDirect(sm, 4, 0)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("pending", models.PriorityHigh, 1))
	if err := sm.CancelTask("pending"); err != nil {
		t.Fatalf("CancelTask(pending): %v", err)
	}
	if got, _ := sm.GetTask("pending"); got.Status != models.TaskStatusCancelled {
		t.Errorf("status = %s, want cancelled", got.Status)
	}
	if high, _ := queueLen(sm); high != 0 {
		t.Errorf("cancelled task still queued (len %d)", high)
	}

	sm.AddTask(pendingTask("running", models.PriorityHigh, 1))
	eng.runSchedulingCycle()
	if err := sm.CancelTask("running"); err == nil {
		t.Error("cancelling a running task should error")
	}
	if err := sm.CancelTask("missing"); err == nil {
		t.Error("cancelling an unknown task should error")
	}
}

// --- agent expiry ---------------------------------------------------------

func TestExpireStaleAgents(t *testing.T) {
	sm := newTestManager(t)
	sm.RegisterAgent("node-1", "node-1:9090", []*models.GPU{
		{ID: "node-1-gpu-0", Model: "V100", Memory: 16000},
	})
	setQuotaDirect(sm, 1, 0)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("t1", models.PriorityHigh, 1))
	eng.runSchedulingCycle()
	if got, _ := sm.GetTask("t1"); got.Status != models.TaskStatusRunning {
		t.Fatalf("setup: task not running (%s)", got.Status)
	}

	// Backdate the heartbeat so the agent is stale.
	sm.Update(func(st *State) bool {
		st.Agents["node-1"].LastHeartbeat = time.Now().Add(-time.Minute)
		return false
	})

	expired := sm.ExpireStaleAgents(15 * time.Second)
	if len(expired) != 1 || expired[0] != "node-1" {
		t.Fatalf("expired = %v, want [node-1]", expired)
	}
	for _, g := range sm.ListGPUs() {
		if g.Status != models.GPUStatusOffline {
			t.Errorf("GPU %s = %s, want offline", g.ID, g.Status)
		}
	}
	if got, _ := sm.GetTask("t1"); got.Status != models.TaskStatusFailed {
		t.Errorf("task status = %s, want failed", got.Status)
	}
	if q := sm.GetQuota(); q.OnlineUsed != 0 {
		t.Errorf("OnlineUsed = %d, want 0 after agent expiry", q.OnlineUsed)
	}
}

// --- dispatch dedup -------------------------------------------------------

func TestDispatchHappensOnce(t *testing.T) {
	sm := newTestManager(t)
	sm.RegisterAgent("node-1", "node-1:9090", []*models.GPU{
		{ID: "node-1-gpu-0", Model: "V100", Memory: 16000},
	})
	setQuotaDirect(sm, 1, 0)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("t1", models.PriorityHigh, 1))
	eng.runSchedulingCycle()

	first := sm.TakeDispatchableTasks("node-1")
	if len(first) != 1 || first[0].ID != "t1" {
		t.Fatalf("first dispatch = %v, want [t1]", first)
	}
	sm.MarkDispatched([]string{"t1"})

	if again := sm.TakeDispatchableTasks("node-1"); len(again) != 0 {
		t.Errorf("task dispatched twice: %v", again)
	}
}

// --- GPU telemetry --------------------------------------------------------

func TestTelemetryDoesNotChangeAllocationStatus(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 1, "V100")
	setQuotaDirect(sm, 1, 0)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("t1", models.PriorityHigh, 1))
	eng.runSchedulingCycle()

	// An agent heartbeat reporting telemetry must not flip the busy GPU.
	sm.UpdateGPUTelemetry([]GPUTelemetry{{ID: "node-1-gpu-0", Utilization: 0, MemoryUsed: 0}})

	gpus := sm.ListGPUs()
	if gpus[0].Status != models.GPUStatusBusy {
		t.Errorf("GPU status = %s, want busy (telemetry must not change it)", gpus[0].Status)
	}
}

// --- snapshot round-trip --------------------------------------------------

func TestSnapshotRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sm := NewStateManager(dir, testLogger(t))
	addIdleGPUs(sm, "node-1", 3, "V100")
	setQuotaDirect(sm, 2, 1)
	sm.AddTask(pendingTask("queued", models.PriorityHigh, 1))
	if err := sm.SaveSnapshot(); err != nil {
		t.Fatalf("SaveSnapshot: %v", err)
	}

	restored := NewStateManager(dir, testLogger(t))
	if err := restored.LoadSnapshot(); err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if got, ok := restored.GetTask("queued"); !ok || got.Status != models.TaskStatusPending {
		t.Errorf("restored task missing or wrong status")
	}
	if len(restored.ListGPUs()) != 3 {
		t.Errorf("restored %d GPUs, want 3", len(restored.ListGPUs()))
	}
	// The queue entry must be the same pointer as the Tasks-map entry.
	restored.Read(func(st *State) {
		if len(st.HighPriorityQueue) != 1 {
			t.Fatalf("restored queue len %d, want 1", len(st.HighPriorityQueue))
		}
		if st.HighPriorityQueue[0] != st.Tasks["queued"] {
			t.Error("queue entry is not the canonical task pointer after load")
		}
	})
}

// --- concurrency ----------------------------------------------------------

// TestConcurrentAccess exercises the scheduler under concurrent mutation and
// reads. Run with -race it proves the state is properly synchronized: the old
// design crashed here with "concurrent map iteration and map write".
func TestConcurrentAccess(t *testing.T) {
	sm := newTestManager(t)
	setQuotaDirect(sm, 1000, 1000)
	eng := newActiveEngine(t, sm)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	run := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					f()
				}
			}
		}()
	}

	run(func() { eng.runSchedulingCycle() })
	run(func() { _ = sm.ListGPUs(); _ = sm.ListTasks(); _ = sm.GetQuota() })
	run(func() { sm.ExpireStaleAgents(time.Hour) })
	run(func() {
		for i := 0; i < 20; i++ {
			ids := []string{}
			for _, tk := range sm.TakeDispatchableTasks(fmt.Sprintf("node-%d", i)) {
				ids = append(ids, tk.ID)
			}
			sm.MarkDispatched(ids)
		}
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			node := fmt.Sprintf("node-%d", i%20)
			sm.RegisterAgent(node, node+":9090", []*models.GPU{
				{ID: fmt.Sprintf("%s-gpu-0", node), Model: "V100", Memory: 16000},
			})
			_ = sm.UpdateAgentHeartbeat(node)
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			sm.AddTask(pendingTask(fmt.Sprintf("t-%d", i), models.PriorityHigh, 1))
		}
	}()

	time.Sleep(250 * time.Millisecond)
	close(stop)
	wg.Wait()
}
