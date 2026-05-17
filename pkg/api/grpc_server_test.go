package api

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/api/proto"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
	"google.golang.org/grpc"
)

func newTestGRPC(t *testing.T) (*GRPCServer, *scheduler.StateManager, *scheduler.Engine) {
	t.Helper()
	log := testAPILogger(t)
	sm := scheduler.NewStateManager(t.TempDir(), log)
	eng := scheduler.NewEngine(sm, log)
	eng.SetActive(true)
	return NewGRPCServer(sm, eng, log, "test-scheduler"), sm, eng
}

// mockHeartbeatStream is a minimal SchedulerService_HeartbeatServer: it replays
// a fixed list of requests then EOF, and records every response sent.
type mockHeartbeatStream struct {
	grpc.ServerStream
	ctx     context.Context
	recv    []*proto.HeartbeatRequest
	recvIdx int
	sent    []*proto.HeartbeatResponse
}

func (m *mockHeartbeatStream) Recv() (*proto.HeartbeatRequest, error) {
	if m.recvIdx >= len(m.recv) {
		return nil, io.EOF
	}
	r := m.recv[m.recvIdx]
	m.recvIdx++
	return r, nil
}

func (m *mockHeartbeatStream) Send(resp *proto.HeartbeatResponse) error {
	m.sent = append(m.sent, resp)
	return nil
}

func (m *mockHeartbeatStream) Context() context.Context { return m.ctx }

// scheduleOneTask registers an agent with one GPU and schedules a task onto it.
func scheduleOneTask(t *testing.T, gs *GRPCServer, sm *scheduler.StateManager, eng *scheduler.Engine) {
	t.Helper()
	if _, err := gs.RegisterAgent(context.Background(), &proto.RegisterRequest{
		AgentId: "node-1",
		Address: "node-1:9090",
		Gpus:    []*proto.GPU{{Id: "node-1-gpu-0", Model: "V100", Memory: 16000}},
	}); err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	sm.SetQuota(1.0, 0.0) // 1 GPU -> online quota 1
	sm.AddTask(&models.Task{
		ID: "t1", Priority: models.PriorityHigh, GPUCount: 1,
		Command: "x", Status: models.TaskStatusPending, CreatedAt: time.Now(),
	})
	eng.TriggerSchedule()
	if got, _ := sm.GetTask("t1"); got.Status != models.TaskStatusRunning {
		t.Fatalf("setup: task not running (%s)", got.Status)
	}
}

func TestGRPC_RegisterAgent(t *testing.T) {
	gs, sm, _ := newTestGRPC(t)
	resp, err := gs.RegisterAgent(context.Background(), &proto.RegisterRequest{
		AgentId: "node-1",
		Address: "node-1:9090",
		Gpus:    []*proto.GPU{{Id: "node-1-gpu-0", Model: "V100", Memory: 16000}},
	})
	if err != nil || !resp.Success {
		t.Fatalf("RegisterAgent: err=%v resp=%+v", err, resp)
	}
	if len(sm.ListGPUs()) != 1 {
		t.Errorf("want 1 GPU registered, got %d", len(sm.ListGPUs()))
	}
}

func TestGRPC_HeartbeatDispatchesEachTaskOnce(t *testing.T) {
	gs, sm, eng := newTestGRPC(t)
	scheduleOneTask(t, gs, sm, eng)

	stream := &mockHeartbeatStream{
		ctx: context.Background(),
		recv: []*proto.HeartbeatRequest{
			{AgentId: "node-1", Timestamp: time.Now().Unix()},
			{AgentId: "node-1", Timestamp: time.Now().Unix()},
		},
	}
	if err := gs.Heartbeat(stream); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	if len(stream.sent) != 2 {
		t.Fatalf("want 2 responses, got %d", len(stream.sent))
	}
	if len(stream.sent[0].Tasks) != 1 {
		t.Errorf("first heartbeat: dispatched %d tasks, want 1", len(stream.sent[0].Tasks))
	}
	if len(stream.sent[1].Tasks) != 0 {
		t.Errorf("second heartbeat: dispatched %d tasks, want 0 (already dispatched)", len(stream.sent[1].Tasks))
	}
	if !stream.sent[0].IsMaster {
		t.Error("active scheduler should report IsMaster in heartbeat")
	}
}

func TestGRPC_TaskFinishedReleases(t *testing.T) {
	gs, sm, eng := newTestGRPC(t)
	scheduleOneTask(t, gs, sm, eng)

	resp, err := gs.TaskFinished(context.Background(), &proto.TaskFinishedRequest{
		TaskId: "t1", Status: "success",
	})
	if err != nil || !resp.Success {
		t.Fatalf("TaskFinished: err=%v resp=%+v", err, resp)
	}
	if got, _ := sm.GetTask("t1"); got.Status != models.TaskStatusSuccess {
		t.Errorf("task status = %s, want success", got.Status)
	}
	if q := sm.GetQuota(); q.OnlineUsed != 0 {
		t.Errorf("OnlineUsed = %d, want 0 after completion", q.OnlineUsed)
	}

	resp, err = gs.TaskFinished(context.Background(), &proto.TaskFinishedRequest{
		TaskId: "t1", Status: "bogus",
	})
	if err != nil {
		t.Fatalf("TaskFinished(bogus): %v", err)
	}
	if resp.Success {
		t.Error("TaskFinished with invalid status should not succeed")
	}
}

func TestGRPC_Ping(t *testing.T) {
	gs, _, eng := newTestGRPC(t)

	resp, err := gs.Ping(context.Background(), &proto.PingRequest{SenderId: "peer"})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if resp.ResponderId != "test-scheduler" {
		t.Errorf("ResponderId = %q, want test-scheduler", resp.ResponderId)
	}
	if !resp.IsMaster {
		t.Error("active scheduler should report IsMaster")
	}

	eng.SetActive(false)
	resp, _ = gs.Ping(context.Background(), &proto.PingRequest{SenderId: "peer"})
	if resp.IsMaster {
		t.Error("inactive scheduler should not report IsMaster")
	}
}
