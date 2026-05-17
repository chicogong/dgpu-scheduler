package api

import (
	"context"
	"time"

	"github.com/chicogong/dgpu-scheduler/api/proto"
	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// Replicator runs on the active master and streams full state snapshots to the
// standby scheduler over the ReplicationService.SyncState RPC. It reconnects
// automatically if the stream drops.
type Replicator struct {
	state    *scheduler.StateManager
	peerAddr string
	interval time.Duration
	logger   *logger.Logger
	stopCh   chan struct{}
}

// NewReplicator creates a replicator that pushes state to peerAddr.
func NewReplicator(state *scheduler.StateManager, peerAddr string, interval time.Duration, log *logger.Logger) *Replicator {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	return &Replicator{
		state:    state,
		peerAddr: peerAddr,
		interval: interval,
		logger:   log,
		stopCh:   make(chan struct{}),
	}
}

// Start begins replication in the background.
func (r *Replicator) Start() {
	r.logger.Info("Starting state replication", zap.String("peer", r.peerAddr))
	go r.run()
}

// Stop stops replication.
func (r *Replicator) Stop() { close(r.stopCh) }

func (r *Replicator) run() {
	for {
		select {
		case <-r.stopCh:
			return
		default:
		}
		if err := r.replicate(); err != nil {
			r.logger.Warn("Replication session ended; will retry", zap.Error(err))
		}
		select {
		case <-r.stopCh:
			return
		case <-time.After(r.interval):
		}
	}
}

// replicate opens a SyncState stream and pushes a snapshot every interval. It
// returns when the stream fails or Stop is called.
func (r *Replicator) replicate() error {
	conn, err := grpc.NewClient(r.peerAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := proto.NewReplicationServiceClient(conn).SyncState(ctx)
	if err != nil {
		return err
	}

	// Drain acknowledgements so the stream's flow control does not stall.
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()

	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		if err := r.sendSnapshot(stream); err != nil {
			return err
		}
		select {
		case <-r.stopCh:
			return stream.CloseSend()
		case <-ticker.C:
		}
	}
}

func (r *Replicator) sendSnapshot(stream proto.ReplicationService_SyncStateClient) error {
	data, version, err := r.state.ExportState()
	if err != nil {
		return err
	}
	return stream.Send(&proto.StateUpdate{
		Data:      data,
		Version:   version,
		Timestamp: time.Now().Unix(),
	})
}

// FailoverMonitor runs on the standby scheduler. It periodically pings the
// master; after enough consecutive failures it promotes the local engine to
// active, making this node the master.
//
// Note: this is a basic failover. It does not fence against a network
// partition (split-brain) — that would require the shared-storage liveness
// marker described in the design doc, which is left as future work.
type FailoverMonitor struct {
	engine      *scheduler.Engine
	peerAddr    string
	interval    time.Duration
	maxMissed   int
	schedulerID string
	logger      *logger.Logger
	stopCh      chan struct{}
}

// NewFailoverMonitor creates a monitor that promotes the engine if the master
// at peerAddr is unreachable for longer than timeout.
func NewFailoverMonitor(
	engine *scheduler.Engine,
	peerAddr string,
	interval, timeout time.Duration,
	schedulerID string,
	log *logger.Logger,
) *FailoverMonitor {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	maxMissed := int(timeout / interval)
	if maxMissed < 1 {
		maxMissed = 1
	}
	return &FailoverMonitor{
		engine:      engine,
		peerAddr:    peerAddr,
		interval:    interval,
		maxMissed:   maxMissed,
		schedulerID: schedulerID,
		logger:      log,
		stopCh:      make(chan struct{}),
	}
}

// Start begins monitoring in the background.
func (m *FailoverMonitor) Start() {
	m.logger.Info("Starting failover monitor",
		zap.String("master", m.peerAddr),
		zap.Int("max_missed_pings", m.maxMissed),
	)
	go m.run()
}

// Stop stops the monitor.
func (m *FailoverMonitor) Stop() { close(m.stopCh) }

func (m *FailoverMonitor) run() {
	conn, err := grpc.NewClient(m.peerAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		m.logger.Error("Failover monitor could not create client", zap.Error(err))
		return
	}
	defer func() { _ = conn.Close() }()
	client := proto.NewReplicationServiceClient(conn)

	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	missed := 0
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			if m.engine.IsActive() {
				return // already promoted
			}
			if m.pingMaster(client) {
				if missed > 0 {
					m.logger.Info("Master reachable again", zap.Int("missed_pings", missed))
				}
				missed = 0
				continue
			}
			missed++
			m.logger.Warn("Master ping failed", zap.Int("missed_pings", missed))
			if missed >= m.maxMissed {
				m.logger.Warn("Master unreachable; promoting this scheduler to master")
				m.engine.SetActive(true)
				return
			}
		}
	}
}

// pingMaster reports whether the master answered and identifies as master.
func (m *FailoverMonitor) pingMaster(client proto.ReplicationServiceClient) bool {
	ctx, cancel := context.WithTimeout(context.Background(), m.interval)
	defer cancel()
	resp, err := client.Ping(ctx, &proto.PingRequest{
		SenderId:  m.schedulerID,
		Timestamp: time.Now().Unix(),
	})
	return err == nil && resp.IsMaster
}
