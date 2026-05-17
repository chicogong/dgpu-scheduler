package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/chicogong/dgpu-scheduler/api/proto"
	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// errMasterUnavailable signals that the connected scheduler reported it is not
// the active master, so the client should fail over to the other address.
var errMasterUnavailable = errors.New("connected scheduler is not the active master")

// Client is the gRPC client for agent-scheduler communication.
type Client struct {
	agentID     string
	masterAddr  string
	standbyAddr string
	currentAddr string

	// connection timing (seconds, from config)
	retryInterval     time.Duration
	maxRetryInterval  time.Duration
	connectionTimeout time.Duration
	heartbeatInterval time.Duration

	conn            *grpc.ClientConn
	client          proto.SchedulerServiceClient
	logger          *logger.Logger
	heartbeatStream proto.SchedulerService_HeartbeatClient

	// seenTasks tracks every task ID the agent has ever been asked to run so
	// that a task included in multiple heartbeat responses is executed once.
	seenTasks sync.Map // task_id -> struct{}
}

// NewClient creates a new gRPC client. Timing values are in seconds and a
// non-positive value falls back to a sane default.
func NewClient(agentID, masterAddr, standbyAddr string, retryInterval, maxRetryInterval, connectionTimeout, heartbeatInterval int, log *logger.Logger) *Client {
	return &Client{
		agentID:           agentID,
		masterAddr:        masterAddr,
		standbyAddr:       standbyAddr,
		currentAddr:       masterAddr, // start with master
		retryInterval:     secondsOrDefault(retryInterval, 1),
		maxRetryInterval:  secondsOrDefault(maxRetryInterval, 30),
		connectionTimeout: secondsOrDefault(connectionTimeout, 5),
		heartbeatInterval: secondsOrDefault(heartbeatInterval, 5),
		logger:            log,
	}
}

// secondsOrDefault converts a seconds count to a Duration, using def when n<=0.
func secondsOrDefault(n, def int) time.Duration {
	if n <= 0 {
		n = def
	}
	return time.Duration(n) * time.Second
}

// nextBackoff doubles the current backoff, capped at max. It is a pure helper
// so the progression can be unit-tested.
func nextBackoff(current, max time.Duration) time.Duration {
	next := current * 2
	if next > max || next <= 0 {
		return max
	}
	return next
}

// otherAddr returns the scheduler address to fail over to. When no standby is
// configured it returns the master so the client keeps retrying it.
func (c *Client) otherAddr(current string) string {
	if c.standbyAddr == "" {
		return c.masterAddr
	}
	if current == c.masterAddr {
		return c.standbyAddr
	}
	return c.masterAddr
}

// Run owns the full client lifecycle: connect, register and run the heartbeat
// loop. On any failure it closes the connection, backs off with exponential
// growth, alternates the scheduler address and retries until ctx is cancelled.
func (c *Client) Run(ctx context.Context, gpus []models.GPU, detector *GPUDetector, executor *TaskExecutor) {
	backoff := c.retryInterval

	for {
		if ctx.Err() != nil {
			return
		}

		err := c.runOnce(ctx, gpus, detector, executor)
		if ctx.Err() != nil {
			return
		}

		// A nil error here means the session ended for a non-error reason
		// (e.g. ctx cancelled), already handled above. Any error triggers
		// a backoff + failover retry.
		if errors.Is(err, errMasterUnavailable) {
			c.logger.Warn("Scheduler is not the active master, failing over",
				zap.String("address", c.currentAddr),
			)
		} else if err != nil {
			c.logger.Error("Scheduler session ended, will reconnect",
				zap.String("address", c.currentAddr),
				zap.Error(err),
			)
		}

		// Switch to the other scheduler address before retrying.
		c.currentAddr = c.otherAddr(c.currentAddr)

		c.logger.Info("Reconnecting after backoff",
			zap.String("next_address", c.currentAddr),
			zap.Duration("backoff", backoff),
		)

		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}

		backoff = nextBackoff(backoff, c.maxRetryInterval)
	}
}

// runOnce performs a single connect+register+heartbeat session. It returns when
// the session ends; the returned error (if any) describes why. The backoff is
// reset to retryInterval once connect+register succeed.
func (c *Client) runOnce(ctx context.Context, gpus []models.GPU, detector *GPUDetector, executor *TaskExecutor) error {
	if err := c.connect(); err != nil {
		return err
	}
	defer c.closeConn()

	if err := c.register(ctx, gpus); err != nil {
		return err
	}

	// Connected and registered successfully: callers reset their backoff.
	return c.runHeartbeat(ctx, gpus, detector, executor)
}

// connect establishes the gRPC connection to c.currentAddr.
func (c *Client) connect() error {
	c.logger.Info("Connecting to scheduler", zap.String("address", c.currentAddr))

	conn, err := grpc.NewClient(
		c.currentAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}

	c.conn = conn
	c.client = proto.NewSchedulerServiceClient(conn)

	c.logger.Info("Connected to scheduler", zap.String("address", c.currentAddr))
	return nil
}

// register registers the agent with the scheduler. A connectionTimeout is
// applied so a dead/unresponsive scheduler is detected as a connection failure.
func (c *Client) register(ctx context.Context, gpus []models.GPU) error {
	protoGPUs := make([]*proto.GPU, len(gpus))
	for i, gpu := range gpus {
		protoGPUs[i] = &proto.GPU{
			Id:          gpu.ID,
			DeviceIndex: int32(gpu.DeviceIndex),
			Model:       gpu.Model,
			Memory:      gpu.Memory,
		}
	}

	req := &proto.RegisterRequest{
		AgentId: c.agentID,
		Address: c.currentAddr,
		Gpus:    protoGPUs,
	}

	regCtx, cancel := context.WithTimeout(ctx, c.connectionTimeout)
	defer cancel()

	resp, err := c.client.RegisterAgent(regCtx, req)
	if err != nil {
		return fmt.Errorf("failed to register: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("registration failed: %s", resp.Message)
	}

	c.logger.Info("Agent registered successfully",
		zap.String("agent_id", c.agentID),
		zap.String("message", resp.Message),
	)
	return nil
}

// runHeartbeat opens the bidirectional heartbeat stream and runs the sender and
// receiver until either fails or ctx is cancelled. It returns the first error.
func (c *Client) runHeartbeat(ctx context.Context, gpus []models.GPU, detector *GPUDetector, executor *TaskExecutor) error {
	// Scope the stream to this session so a failure cancels both goroutines.
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := c.client.Heartbeat(streamCtx)
	if err != nil {
		return fmt.Errorf("failed to start heartbeat: %w", err)
	}
	c.heartbeatStream = stream

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		errCh <- c.heartbeatSender(streamCtx, gpus, detector)
	}()
	go func() {
		defer wg.Done()
		errCh <- c.heartbeatReceiver(streamCtx, executor)
	}()

	// Wait for the first goroutine to exit, then tear the session down.
	sessionErr := <-errCh
	cancel()
	_ = stream.CloseSend()
	wg.Wait()

	if sessionErr == nil {
		// Surface the second goroutine's error if the first exited cleanly.
		select {
		case e := <-errCh:
			sessionErr = e
		default:
		}
	}

	if ctx.Err() != nil {
		return nil
	}
	return sessionErr
}

// heartbeatSender sends periodic heartbeats. It returns on send failure or when
// ctx is cancelled.
func (c *Client) heartbeatSender(ctx context.Context, gpus []models.GPU, detector *GPUDetector) error {
	ticker := time.NewTicker(c.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := c.sendHeartbeat(gpus, detector); err != nil {
				return err
			}
		}
	}
}

// sendHeartbeat sends a single heartbeat populated with real GPU utilization
// and memory usage. If GPU status cannot be read the heartbeat is still sent
// with zero values so liveness reporting is never broken.
func (c *Client) sendHeartbeat(gpus []models.GPU, detector *GPUDetector) error {
	utilByID := make(map[string]float32)
	memByID := make(map[string]int64)

	if detector != nil {
		statuses, err := detector.GetGPUStatus(gpus)
		if err != nil {
			c.logger.Debug("Failed to read GPU status, sending zero utilization",
				zap.Error(err),
			)
		} else {
			for _, s := range statuses {
				utilByID[s.ID] = s.Utilization
				memByID[s.ID] = s.MemoryUsed
			}
		}
	}

	gpuStatuses := make([]*proto.GPUStatus, len(gpus))
	for i, gpu := range gpus {
		gpuStatuses[i] = &proto.GPUStatus{
			Id:          gpu.ID,
			Status:      string(gpu.Status),
			Utilization: utilByID[gpu.ID],
			MemoryUsed:  memByID[gpu.ID],
		}
	}

	req := &proto.HeartbeatRequest{
		AgentId:   c.agentID,
		GpuStatus: gpuStatuses,
		Timestamp: time.Now().Unix(),
	}

	if err := c.heartbeatStream.Send(req); err != nil {
		return fmt.Errorf("failed to send heartbeat: %w", err)
	}

	c.logger.Debug("Heartbeat sent", zap.String("agent_id", c.agentID))
	return nil
}

// shouldRunTask reports whether a task ID has not been seen before, recording
// it as seen. Repeated task IDs (the scheduler may resend running tasks) yield
// false so each task is executed at most once.
func (c *Client) shouldRunTask(taskID string) bool {
	_, loaded := c.seenTasks.LoadOrStore(taskID, struct{}{})
	return !loaded
}

// heartbeatReceiver receives heartbeat responses and dispatches new tasks. It
// returns on receive failure, on master loss, or when ctx is cancelled.
//
// Per the single-report contract it never calls ReportTaskFinished: the
// executor reports every outcome (including start failures) exactly once via
// its results channel.
func (c *Client) heartbeatReceiver(ctx context.Context, executor *TaskExecutor) error {
	for {
		if ctx.Err() != nil {
			return nil
		}

		resp, err := c.heartbeatStream.Recv()
		if err != nil {
			return fmt.Errorf("failed to receive heartbeat response: %w", err)
		}

		c.logger.Debug("Heartbeat response received",
			zap.Bool("is_master", resp.IsMaster),
			zap.Int("task_count", len(resp.Tasks)),
		)

		// The connected scheduler is not the active master: trigger failover.
		if !resp.IsMaster {
			return errMasterUnavailable
		}

		if len(resp.Tasks) == 0 {
			continue
		}

		c.logger.Info("Received tasks from scheduler",
			zap.Int("task_count", len(resp.Tasks)),
		)

		for _, protoTask := range resp.Tasks {
			// Dedup: skip any task ID already seen in a prior heartbeat.
			if !c.shouldRunTask(protoTask.Id) {
				c.logger.Debug("Skipping already-seen task",
					zap.String("task_id", protoTask.Id),
				)
				continue
			}

			task := &models.Task{
				ID:       protoTask.Id,
				Priority: models.Priority(protoTask.Priority),
				GPUCount: int(protoTask.GpuCount),
				Command:  protoTask.Command,
				Env:      protoTask.Env,
				Status:   models.TaskStatusRunning,
			}
			gpuIDs := protoTask.AssignedGpus

			c.logger.Info("Executing task",
				zap.String("task_id", task.ID),
				zap.String("command", task.Command),
				zap.Strings("gpu_ids", gpuIDs),
			)

			// ExecuteTask reports the outcome (success or start failure) via
			// the executor results channel; its return value is advisory.
			if err := executor.ExecuteTask(ctx, task, gpuIDs); err != nil {
				c.logger.Error("Failed to start task",
					zap.String("task_id", task.ID),
					zap.Error(err),
				)
			}
		}
	}
}

// ReportTaskFinished reports task completion to the scheduler. It is the only
// place that sends a TaskFinished RPC and is called solely by the result
// monitor goroutine.
func (c *Client) ReportTaskFinished(ctx context.Context, taskID, status, errorMsg string) error {
	if c.client == nil {
		return fmt.Errorf("not connected to scheduler")
	}

	req := &proto.TaskFinishedRequest{
		TaskId:    taskID,
		Status:    status,
		Error:     errorMsg,
		Timestamp: time.Now().Unix(),
	}

	resp, err := c.client.TaskFinished(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to report task finished: %w", err)
	}
	if !resp.Success {
		return fmt.Errorf("report failed: %s", resp.Message)
	}

	c.logger.Info("Task finished reported",
		zap.String("task_id", taskID),
		zap.String("status", status),
	)
	return nil
}

// closeConn closes the current gRPC connection if one is open.
func (c *Client) closeConn() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}
