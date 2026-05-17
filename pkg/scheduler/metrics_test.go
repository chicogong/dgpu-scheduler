package scheduler

import (
	"testing"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

func TestMetrics(t *testing.T) {
	sm := newTestManager(t)
	// Two agents, two GPUs each → 4 GPUs total.
	sm.RegisterAgent("node-1", "node-1:9090", []*models.GPU{
		{ID: "node-1-gpu-0", Model: "V100"},
		{ID: "node-1-gpu-1", Model: "V100"},
	})
	sm.RegisterAgent("node-2", "node-2:9090", []*models.GPU{
		{ID: "node-2-gpu-0", Model: "V100"},
		{ID: "node-2-gpu-1", Model: "V100"},
	})
	setQuotaDirect(sm, 2, 2)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("running", models.PriorityHigh, 1))
	sm.AddTask(pendingTask("pending", models.PriorityHigh, 99)) // never fits
	eng.runSchedulingCycle()

	m := sm.Metrics()
	if m.TasksRunning != 1 || m.TasksPending != 1 {
		t.Errorf("tasks running/pending = %d/%d, want 1/1", m.TasksRunning, m.TasksPending)
	}
	if m.QueueHigh != 1 {
		t.Errorf("QueueHigh = %d, want 1", m.QueueHigh)
	}
	if m.GPUsBusy != 1 || m.GPUsIdle != 3 {
		t.Errorf("GPUs busy/idle = %d/%d, want 1/3", m.GPUsBusy, m.GPUsIdle)
	}
	if m.AgentsOnline != 2 {
		t.Errorf("AgentsOnline = %d, want 2", m.AgentsOnline)
	}
	if m.QuotaOnlineLimit != 2 || m.QuotaOnlineUsed != 1 {
		t.Errorf("quota online limit/used = %d/%d, want 2/1", m.QuotaOnlineLimit, m.QuotaOnlineUsed)
	}

	// Completing the running task moves it to success and frees its GPU.
	if err := eng.ReleaseTask("running", models.TaskStatusSuccess, nil); err != nil {
		t.Fatalf("ReleaseTask: %v", err)
	}
	m = sm.Metrics()
	if m.TasksSuccess != 1 || m.TasksRunning != 0 {
		t.Errorf("after release: success/running = %d/%d, want 1/0", m.TasksSuccess, m.TasksRunning)
	}
	if m.GPUsBusy != 0 {
		t.Errorf("after release: GPUsBusy = %d, want 0", m.GPUsBusy)
	}
}
