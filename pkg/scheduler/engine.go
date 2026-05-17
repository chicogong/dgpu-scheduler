package scheduler

import (
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"go.uber.org/zap"
)

// Engine is the core scheduling engine. It runs a periodic loop that expires
// stale agents and assigns pending tasks to idle GPUs. Scheduling only happens
// while the engine is active (the active master in an HA pair).
type Engine struct {
	state        *StateManager
	logger       *logger.Logger
	agentTimeout time.Duration
	active       atomic.Bool
	stopCh       chan struct{}
}

// NewEngine creates a new scheduling engine. The engine starts inactive; call
// SetActive(true) to allow it to schedule.
func NewEngine(state *StateManager, log *logger.Logger) *Engine {
	return &Engine{
		state:  state,
		logger: log,
		stopCh: make(chan struct{}),
	}
}

// SetActive enables or disables scheduling. The standby scheduler runs with
// the engine inactive; on promotion it is set active.
func (e *Engine) SetActive(active bool) {
	if e.active.Swap(active) != active {
		e.logger.Info("Scheduling engine active state changed", zap.Bool("active", active))
	}
}

// IsActive reports whether the engine is currently scheduling.
func (e *Engine) IsActive() bool { return e.active.Load() }

// Start begins the periodic loop. Every interval it expires stale agents
// (agents silent for longer than agentTimeout) and runs a scheduling cycle.
func (e *Engine) Start(interval, agentTimeout time.Duration) {
	e.agentTimeout = agentTimeout
	if interval <= 0 {
		interval = 5 * time.Second
	}
	ticker := time.NewTicker(interval)
	go func() {
		for {
			select {
			case <-ticker.C:
				if !e.active.Load() {
					continue
				}
				e.expireStaleAgents()
				e.runSchedulingCycle()
			case <-e.stopCh:
				ticker.Stop()
				return
			}
		}
	}()
}

// Stop stops the scheduling loop.
func (e *Engine) Stop() { close(e.stopCh) }

// TriggerSchedule runs one scheduling cycle immediately (event-driven path).
func (e *Engine) TriggerSchedule() { e.runSchedulingCycle() }

// expireStaleAgents marks unreachable agents offline and frees their GPUs.
func (e *Engine) expireStaleAgents() {
	if e.agentTimeout <= 0 {
		return
	}
	for _, id := range e.state.ExpireStaleAgents(e.agentTimeout) {
		e.logger.Warn("Agent expired due to heartbeat timeout", zap.String("agent_id", id))
	}
}

// runSchedulingCycle assigns pending tasks to idle GPUs, high priority first.
func (e *Engine) runSchedulingCycle() {
	if !e.active.Load() {
		return
	}
	e.state.Update(func(st *State) bool {
		n := e.scheduleQueue(st, &st.HighPriorityQueue)
		n += e.scheduleQueue(st, &st.LowPriorityQueue)
		return n > 0
	})
}

// scheduleQueue tries to schedule each pending task in queue order and
// rewrites the queue in place to keep only the tasks that remain pending.
// The caller must hold the write lock.
func (e *Engine) scheduleQueue(st *State, queue *[]*models.Task) int {
	src := *queue
	kept := src[:0]
	scheduled := 0
	for _, task := range src {
		if task.Status != models.TaskStatusPending {
			continue // cancelled or otherwise no longer schedulable: drop
		}
		if e.allocate(st, task) {
			scheduled++
			continue // now running: drop from the queue
		}
		kept = append(kept, task)
	}
	*queue = kept
	return scheduled
}

// allocate attempts to place a pending task on idle GPUs. It returns true on
// success. The caller must hold the write lock.
func (e *Engine) allocate(st *State, task *models.Task) bool {
	if !hasQuota(st.Quota, task.Priority, task.GPUCount) {
		return false
	}
	gpus := pickIdleGPUs(st.GPUs, task.GPUModel, task.GPUCount)
	if gpus == nil {
		return false
	}

	ids := make([]string, len(gpus))
	now := time.Now()
	for i, g := range gpus {
		taskID := task.ID
		g.Status = models.GPUStatusBusy
		g.CurrentTask = &taskID
		g.UpdatedAt = now
		ids[i] = g.ID
	}

	task.AssignedGPUs = ids
	task.Status = models.TaskStatusRunning
	task.Dispatched = false
	task.StartedAt = &now

	if task.Priority == models.PriorityHigh {
		st.Quota.OnlineUsed += task.GPUCount
	} else {
		st.Quota.BatchUsed += task.GPUCount
	}

	e.logger.Info("Task scheduled",
		zap.String("task_id", task.ID),
		zap.String("priority", string(task.Priority)),
		zap.Int("gpu_count", task.GPUCount),
		zap.Strings("assigned_gpus", ids),
	)
	return true
}

// ReleaseTask frees a task's resources when an agent reports it finished. It
// is idempotent — releasing an already-finished task is a no-op.
func (e *Engine) ReleaseTask(taskID string, status models.TaskStatus, errMsg *string) error {
	found := false
	e.state.Update(func(st *State) bool {
		task, ok := st.Tasks[taskID]
		if !ok {
			return false
		}
		found = true
		if task.Status != models.TaskStatusRunning {
			return false // already released
		}
		releaseTaskLocked(st, task, status, errMsg)
		e.logger.Info("Task released",
			zap.String("task_id", taskID),
			zap.String("status", string(status)),
		)
		return true
	})
	if !found {
		return fmt.Errorf("task not found: %s", taskID)
	}
	// Freed GPUs may let queued tasks run.
	go e.TriggerSchedule()
	return nil
}

// hasQuota reports whether count GPUs are available within the priority quota.
func hasQuota(q *models.Quota, priority models.Priority, count int) bool {
	switch priority {
	case models.PriorityHigh:
		return q.OnlineUsed+count <= q.OnlineQuota
	case models.PriorityLow:
		return q.BatchUsed+count <= q.BatchQuota
	default:
		return false
	}
}

// pickIdleGPUs selects count idle GPUs matching the requested model.
//
// It prefers co-location: when a single node has enough matching idle GPUs the
// whole request is placed on that node (best-fit -- the smallest qualifying
// node, which keeps larger free blocks intact and limits fragmentation). Only
// when no single node can satisfy the request does it span multiple nodes,
// using as few nodes as possible. It returns nil when not enough matching
// idle GPUs exist.
func pickIdleGPUs(all map[string]*models.GPU, model *string, count int) []*models.GPU {
	if count <= 0 {
		return nil
	}

	byNode := make(map[string][]*models.GPU)
	total := 0
	for _, g := range all {
		if g.Status != models.GPUStatusIdle {
			continue
		}
		if model != nil && *model != "" && *model != g.Model {
			continue
		}
		byNode[g.NodeID] = append(byNode[g.NodeID], g)
		total++
	}
	if total < count {
		return nil
	}

	// Best-fit single node: the smallest node that still covers the request.
	best := ""
	bestSize := -1
	for node, gpus := range byNode {
		if len(gpus) < count {
			continue
		}
		if bestSize == -1 || len(gpus) < bestSize || (len(gpus) == bestSize && node < best) {
			best, bestSize = node, len(gpus)
		}
	}
	if bestSize != -1 {
		return sortGPUs(byNode[best])[:count]
	}

	// No single node fits: span nodes, largest first, to use as few as possible.
	nodes := make([]string, 0, len(byNode))
	for node := range byNode {
		nodes = append(nodes, node)
	}
	sort.Slice(nodes, func(i, j int) bool {
		if a, b := len(byNode[nodes[i]]), len(byNode[nodes[j]]); a != b {
			return a > b
		}
		return nodes[i] < nodes[j]
	})
	selected := make([]*models.GPU, 0, count)
	for _, node := range nodes {
		for _, g := range sortGPUs(byNode[node]) {
			if len(selected) == count {
				return selected
			}
			selected = append(selected, g)
		}
	}
	return selected
}

// sortGPUs returns a copy of gpus ordered deterministically by ID.
func sortGPUs(gpus []*models.GPU) []*models.GPU {
	out := append([]*models.GPU(nil), gpus...)
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
