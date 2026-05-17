package agent

import (
	"context"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/api"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
)

// TestAgentFailsOverToStandby exercises the agent reconnection loop: pointed at
// a dead master address, the client must back off, fail over to the live
// standby address and register there.
func TestAgentFailsOverToStandby(t *testing.T) {
	log := agentTestLogger(t)

	// The standby is the only live scheduler.
	sm := scheduler.NewStateManager(t.TempDir(), log)
	eng := scheduler.NewEngine(sm, log)
	eng.SetActive(true)
	grpcSrv := api.NewGRPCServer(sm, eng, log, "standby-master")
	standbyAddr := freeLocalAddr(t)
	if err := grpcSrv.Start(standbyAddr); err != nil {
		t.Fatalf("gRPC server start: %v", err)
	}
	t.Cleanup(grpcSrv.Stop)

	deadMaster := freeLocalAddr(t) // nothing is listening there

	gpus := []models.GPU{
		{ID: "fo-node-gpu-0", NodeID: "fo-node", DeviceIndex: 0, Model: "V100", Memory: 16000, Status: models.GPUStatusIdle},
	}
	executor := NewTaskExecutor("process", t.TempDir(), "", log)
	// Master dead, standby alive; short timeouts so failover is quick.
	client := NewClient("fo-node", deadMaster, standbyAddr, 1, 3, 1, 1, log)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go client.Run(ctx, gpus, nil, executor)

	if !waitFor(20*time.Second, func() bool { return len(sm.ListGPUs()) == 1 }) {
		t.Fatal("agent did not fail over from the dead master to the live standby")
	}
}
