package api

import (
	"net"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
)

// freeAddr returns a currently-free loopback address.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// waitUntil polls cond until it is true or timeout elapses.
func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return cond()
}

// TestReplicationPropagatesState starts a real standby gRPC server and verifies
// that a Replicator running on the master streams the full state to it through
// the ReplicationService.SyncState RPC.
func TestReplicationPropagatesState(t *testing.T) {
	log := testAPILogger(t)

	// Standby: empty state, inactive engine, gRPC server serving SyncState.
	standbySM := scheduler.NewStateManager(t.TempDir(), log)
	standbyEng := scheduler.NewEngine(standbySM, log) // stays inactive
	standbyGRPC := NewGRPCServer(standbySM, standbyEng, log, "standby")
	addr := freeAddr(t)
	if err := standbyGRPC.Start(addr); err != nil {
		t.Fatalf("standby gRPC start: %v", err)
	}
	t.Cleanup(standbyGRPC.Stop)

	// Master: has a GPU and a task to replicate.
	masterSM := scheduler.NewStateManager(t.TempDir(), log)
	masterSM.AddGPU(&models.GPU{ID: "g0", Model: "V100", Status: models.GPUStatusIdle})
	masterSM.AddTask(&models.Task{
		ID: "rep-task", Priority: models.PriorityHigh, GPUCount: 1,
		Command: "x", Status: models.TaskStatusPending, CreatedAt: time.Now(),
	})

	repl := NewReplicator(masterSM, addr, 80*time.Millisecond, log)
	repl.Start()
	t.Cleanup(repl.Stop)

	if !waitUntil(10*time.Second, func() bool {
		_, ok := standbySM.GetTask("rep-task")
		return ok && len(standbySM.ListGPUs()) == 1
	}) {
		t.Fatalf("standby did not receive replicated state: tasks=%d gpus=%d",
			len(standbySM.ListTasks()), len(standbySM.ListGPUs()))
	}
}

// TestFailoverMonitorPromotesOnDeadMaster verifies the monitor promotes the
// local engine when the master cannot be reached.
func TestFailoverMonitorPromotesOnDeadMaster(t *testing.T) {
	log := testAPILogger(t)
	sm := scheduler.NewStateManager(t.TempDir(), log)
	eng := scheduler.NewEngine(sm, log) // inactive

	deadAddr := freeAddr(t) // nothing is listening there
	monitor := NewFailoverMonitor(eng, deadAddr, 100*time.Millisecond, 300*time.Millisecond, "standby", log)
	monitor.Start()
	t.Cleanup(monitor.Stop)

	if !waitUntil(10*time.Second, eng.IsActive) {
		t.Fatal("failover monitor did not promote the engine when the master was unreachable")
	}
}

// TestFailoverMonitorStaysWhenMasterAlive verifies the monitor does NOT promote
// while a real master answers Ping as the active master.
func TestFailoverMonitorStaysWhenMasterAlive(t *testing.T) {
	log := testAPILogger(t)

	masterSM := scheduler.NewStateManager(t.TempDir(), log)
	masterEng := scheduler.NewEngine(masterSM, log)
	masterEng.SetActive(true)
	masterGRPC := NewGRPCServer(masterSM, masterEng, log, "master")
	addr := freeAddr(t)
	if err := masterGRPC.Start(addr); err != nil {
		t.Fatalf("master gRPC start: %v", err)
	}
	t.Cleanup(masterGRPC.Stop)

	standbyEng := scheduler.NewEngine(scheduler.NewStateManager(t.TempDir(), log), log)
	monitor := NewFailoverMonitor(standbyEng, addr, 80*time.Millisecond, 240*time.Millisecond, "standby", log)
	monitor.Start()
	t.Cleanup(monitor.Stop)

	// Well past the promotion window, the standby must still be inactive.
	time.Sleep(1 * time.Second)
	if standbyEng.IsActive() {
		t.Error("failover monitor promoted the standby while the master was alive")
	}
}
