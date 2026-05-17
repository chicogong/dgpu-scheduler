package agent

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/api"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
)

// freeLocalAddr returns a currently-free loopback address.
func freeLocalAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// waitFor polls cond until it is true or timeout elapses.
func waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cond()
}

// TestAgentSchedulerIntegration runs a real scheduler gRPC server and a real
// agent client over a loopback connection: the agent registers, the scheduler
// schedules and dispatches a task, the agent executes it as a local process,
// and the completion flows back so the task succeeds and its GPUs are freed.
func TestAgentSchedulerIntegration(t *testing.T) {
	log := agentTestLogger(t)

	// --- scheduler side ---
	sm := scheduler.NewStateManager(t.TempDir(), log)
	sm.SetQuota(1.0, 0.0) // all GPUs available to high-priority tasks
	eng := scheduler.NewEngine(sm, log)
	eng.SetActive(true)
	eng.Start(150*time.Millisecond, 30*time.Second)
	t.Cleanup(eng.Stop)

	grpcSrv := api.NewGRPCServer(sm, eng, log, "itest-master")
	addr := freeLocalAddr(t)
	if err := grpcSrv.Start(addr); err != nil {
		t.Fatalf("gRPC server start: %v", err)
	}
	t.Cleanup(grpcSrv.Stop)

	// --- agent side ---
	gpus := []models.GPU{
		{ID: "itest-node-gpu-0", NodeID: "itest-node", DeviceIndex: 0, Model: "V100", Memory: 16000, Status: models.GPUStatusIdle},
		{ID: "itest-node-gpu-1", NodeID: "itest-node", DeviceIndex: 1, Model: "V100", Memory: 16000, Status: models.GPUStatusIdle},
	}
	executor := NewTaskExecutor("process", t.TempDir(), "", log)
	client := NewClient("itest-node", addr, "", 1, 5, 5, 1, log)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// Result reporter — the single place that reports task outcomes, mirroring
	// cmd/agent/main.go.
	go func() {
		for r := range executor.GetTaskResults() {
			_ = client.ReportTaskFinished(ctx, r.TaskID, r.Status, r.Error)
		}
	}()
	go client.Run(ctx, gpus, nil, executor)

	// 1. The agent registers its two GPUs with the scheduler.
	if !waitFor(10*time.Second, func() bool { return len(sm.ListGPUs()) == 2 }) {
		t.Fatalf("agent did not register: scheduler sees %d GPUs", len(sm.ListGPUs()))
	}

	// 2. A submitted task is scheduled, dispatched, executed and completes.
	sm.AddTask(&models.Task{
		ID: "itest-task", Priority: models.PriorityHigh, GPUCount: 1,
		Command: "echo integration-ok", Status: models.TaskStatusPending, CreatedAt: time.Now(),
	})
	eng.TriggerSchedule()

	if !waitFor(15*time.Second, func() bool {
		tk, ok := sm.GetTask("itest-task")
		return ok && tk.Status == models.TaskStatusSuccess
	}) {
		tk, _ := sm.GetTask("itest-task")
		t.Fatalf("task did not complete successfully: status=%s", tk.Status)
	}

	// 3. The task's GPUs are released back to idle after completion.
	if !waitFor(5*time.Second, func() bool {
		for _, g := range sm.ListGPUs() {
			if g.Status != models.GPUStatusIdle {
				return false
			}
		}
		return true
	}) {
		t.Error("GPUs were not released to idle after task completion")
	}
}
