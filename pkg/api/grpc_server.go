package api

import (
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/chicogong/dgpu-scheduler/api/proto"
	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

// GRPCServer implements the gRPC services for agent communication and
// master-standby replication.
type GRPCServer struct {
	proto.UnimplementedSchedulerServiceServer
	proto.UnimplementedReplicationServiceServer

	state       *scheduler.StateManager
	engine      *scheduler.Engine
	logger      *logger.Logger
	server      *grpc.Server
	schedulerID string
}

// NewGRPCServer creates a new gRPC server. Whether this scheduler is the
// active master is derived from the engine's active state, so a standby that
// is promoted automatically begins reporting itself as master.
func NewGRPCServer(
	state *scheduler.StateManager,
	engine *scheduler.Engine,
	log *logger.Logger,
	schedulerID string,
) *GRPCServer {
	return &GRPCServer{
		state:       state,
		engine:      engine,
		logger:      log,
		schedulerID: schedulerID,
	}
}

// Start starts the gRPC server.
func (s *GRPCServer) Start(address string) error {
	lis, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}

	s.server = grpc.NewServer()
	proto.RegisterSchedulerServiceServer(s.server, s)
	proto.RegisterReplicationServiceServer(s.server, s)

	s.logger.Info("gRPC server starting", zap.String("address", address))

	go func() {
		if err := s.server.Serve(lis); err != nil {
			s.logger.Error("gRPC server failed", zap.Error(err))
		}
	}()

	return nil
}

// Stop gracefully stops the gRPC server.
func (s *GRPCServer) Stop() {
	if s.server != nil {
		s.server.GracefulStop()
	}
}

// RegisterAgent handles agent registration.
func (s *GRPCServer) RegisterAgent(ctx context.Context, req *proto.RegisterRequest) (*proto.RegisterResponse, error) {
	gpus := make([]*models.GPU, 0, len(req.Gpus))
	for _, pg := range req.Gpus {
		gpus = append(gpus, &models.GPU{
			ID:          pg.Id,
			NodeID:      req.AgentId,
			DeviceIndex: int(pg.DeviceIndex),
			Model:       pg.Model,
			Memory:      pg.Memory,
			Status:      models.GPUStatusIdle,
			UpdatedAt:   time.Now(),
		})
	}

	s.state.RegisterAgent(req.AgentId, req.Address, gpus)

	s.logger.Info("Agent registered",
		zap.String("agent_id", req.AgentId),
		zap.String("address", req.Address),
		zap.Int("gpu_count", len(gpus)),
	)

	return &proto.RegisterResponse{
		Success: true,
		Message: "Agent registered successfully",
	}, nil
}

// Heartbeat handles bidirectional heartbeat streaming. Each request refreshes
// the agent's liveness and GPU telemetry; each response carries any newly
// scheduled tasks for that agent, dispatched exactly once.
func (s *GRPCServer) Heartbeat(stream proto.SchedulerService_HeartbeatServer) error {
	var agentID string

	for {
		req, err := stream.Recv()
		if err == io.EOF {
			s.logger.Debug("Heartbeat stream closed", zap.String("agent_id", agentID))
			return nil
		}
		if err != nil {
			s.logger.Debug("Heartbeat receive error",
				zap.String("agent_id", agentID),
				zap.Error(err),
			)
			return err
		}

		agentID = req.AgentId

		if err := s.state.UpdateAgentHeartbeat(agentID); err != nil {
			s.logger.Warn("Heartbeat from unknown agent", zap.String("agent_id", agentID))
		}

		// GPU telemetry is informational only; it never changes a GPU's
		// scheduler-owned allocation status.
		if len(req.GpuStatus) > 0 {
			telemetry := make([]scheduler.GPUTelemetry, 0, len(req.GpuStatus))
			for _, g := range req.GpuStatus {
				telemetry = append(telemetry, scheduler.GPUTelemetry{
					ID:          g.Id,
					Utilization: g.Utilization,
					MemoryUsed:  g.MemoryUsed,
				})
			}
			s.state.UpdateGPUTelemetry(telemetry)
		}

		// Dispatch tasks scheduled for this agent that have not been sent yet.
		tasks := s.state.TakeDispatchableTasks(agentID)

		resp := &proto.HeartbeatResponse{
			IsMaster:  s.engine.IsActive(),
			Tasks:     toProtoTasks(tasks),
			Timestamp: time.Now().Unix(),
		}
		if err := stream.Send(resp); err != nil {
			s.logger.Error("Heartbeat send error",
				zap.String("agent_id", agentID),
				zap.Error(err),
			)
			return err
		}

		// Only mark tasks dispatched once the response was sent successfully.
		if len(tasks) > 0 {
			ids := make([]string, len(tasks))
			for i := range tasks {
				ids[i] = tasks[i].ID
			}
			s.state.MarkDispatched(ids)
			s.logger.Info("Dispatched tasks to agent",
				zap.String("agent_id", agentID),
				zap.Strings("task_ids", ids),
			)
		}
	}
}

// TaskFinished handles task completion notifications from agents.
func (s *GRPCServer) TaskFinished(ctx context.Context, req *proto.TaskFinishedRequest) (*proto.TaskFinishedResponse, error) {
	var status models.TaskStatus
	switch req.Status {
	case "success":
		status = models.TaskStatusSuccess
	case "failed":
		status = models.TaskStatusFailed
	default:
		return &proto.TaskFinishedResponse{
			Success: false,
			Message: fmt.Sprintf("invalid status: %s", req.Status),
		}, nil
	}

	var errorMsg *string
	if req.Error != "" {
		errorMsg = &req.Error
	}

	s.logger.Info("Task finished",
		zap.String("task_id", req.TaskId),
		zap.String("status", req.Status),
	)

	if err := s.engine.ReleaseTask(req.TaskId, status, errorMsg); err != nil {
		s.logger.Error("Failed to release task",
			zap.String("task_id", req.TaskId),
			zap.Error(err),
		)
		return &proto.TaskFinishedResponse{
			Success: false,
			Message: fmt.Sprintf("failed to release task: %v", err),
		}, nil
	}

	return &proto.TaskFinishedResponse{
		Success: true,
		Message: "Task finished successfully",
	}, nil
}

// SyncState receives full-state snapshots from the active master and applies
// them. The standby scheduler serves this RPC; the master pushes through a
// Replicator client.
func (s *GRPCServer) SyncState(stream proto.ReplicationService_SyncStateServer) error {
	for {
		update, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			s.logger.Debug("Replication stream closed", zap.Error(err))
			return err
		}

		ack := &proto.SyncAck{Version: update.Version, Success: true}
		if err := s.state.ApplyReplicatedState(update.Data); err != nil {
			s.logger.Error("Failed to apply replicated state",
				zap.Int64("version", update.Version),
				zap.Error(err),
			)
			ack.Success = false
		} else {
			s.logger.Debug("Applied replicated state", zap.Int64("version", update.Version))
		}

		if err := stream.Send(ack); err != nil {
			return err
		}
	}
}

// Ping answers master-standby liveness checks.
func (s *GRPCServer) Ping(ctx context.Context, req *proto.PingRequest) (*proto.PingResponse, error) {
	return &proto.PingResponse{
		ResponderId: s.schedulerID,
		IsMaster:    s.engine.IsActive(),
		Timestamp:   time.Now().Unix(),
	}, nil
}

// toProtoTasks converts model tasks to their protobuf representation.
func toProtoTasks(tasks []models.Task) []*proto.Task {
	out := make([]*proto.Task, 0, len(tasks))
	for i := range tasks {
		t := &tasks[i]
		model := ""
		if t.GPUModel != nil {
			model = *t.GPUModel
		}
		out = append(out, &proto.Task{
			Id:           t.ID,
			Priority:     string(t.Priority),
			GpuCount:     int32(t.GPUCount),
			GpuModel:     model,
			Command:      t.Command,
			Env:          t.Env,
			AssignedGpus: t.AssignedGPUs,
		})
	}
	return out
}
