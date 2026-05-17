package scheduler

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"go.uber.org/zap"
)

// Sentinel errors returned by StateManager operations.
var (
	ErrTaskNotFound   = errors.New("task not found")
	ErrTaskNotPending = errors.New("task is not pending")
)

// State is the scheduler's global in-memory state. It is plain data with no
// synchronization of its own: every read or write MUST go through
// StateManager.Read / StateManager.Update (or a StateManager accessor), which
// hold the appropriate lock. Never retain a *State outside such a callback.
type State struct {
	// GPUs is the global GPU pool, keyed by GPU ID. It is the single source
	// of truth for every GPU object.
	GPUs map[string]*models.GPU

	// HighPriorityQueue and LowPriorityQueue hold tasks awaiting scheduling,
	// FIFO within each priority. A task is removed from its queue once it is
	// scheduled or cancelled, so the queues only ever contain pending tasks.
	HighPriorityQueue []*models.Task
	LowPriorityQueue  []*models.Task

	// Tasks holds every task ever submitted, keyed by task ID (history).
	Tasks map[string]*models.Task

	// Agents holds every registered agent, keyed by agent ID.
	Agents map[string]*models.Agent

	// Quota tracks online/batch GPU allocation.
	Quota *models.Quota

	// OnlinePercent and BatchPercent are the quota split. They are retained
	// so the quota can be recomputed whenever the GPU total changes.
	OnlinePercent float64
	BatchPercent  float64

	// Version increments on every scheduler-significant mutation.
	Version int64

	// UpdatedAt is the time of the last mutation.
	UpdatedAt time.Time
}

// GPUTelemetry is a single GPU's runtime telemetry reported by an agent.
type GPUTelemetry struct {
	ID          string
	Utilization float32
	MemoryUsed  int64
}

// StateManager owns the scheduler state and serializes all access to it.
type StateManager struct {
	mu    sync.RWMutex
	state *State

	snapshotDir string
	stopChan    chan struct{}
	logger      *logger.Logger
}

// NewStateManager creates a new state manager.
func NewStateManager(snapshotDir string, log *logger.Logger) *StateManager {
	return &StateManager{
		state: &State{
			GPUs:              make(map[string]*models.GPU),
			HighPriorityQueue: make([]*models.Task, 0),
			LowPriorityQueue:  make([]*models.Task, 0),
			Tasks:             make(map[string]*models.Task),
			Agents:            make(map[string]*models.Agent),
			Quota:             &models.Quota{},
			UpdatedAt:         time.Now(),
		},
		snapshotDir: snapshotDir,
		stopChan:    make(chan struct{}),
		logger:      log,
	}
}

// Update runs fn under the write lock. If fn reports the state changed, the
// version is bumped. fn may mutate the state freely; it must not call back
// into StateManager (that would deadlock).
func (sm *StateManager) Update(fn func(*State) bool) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if fn(sm.state) {
		sm.state.Version++
		sm.state.UpdatedAt = time.Now()
	}
}

// Read runs fn under the read lock. fn must not retain or mutate the State.
func (sm *StateManager) Read(fn func(*State)) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	fn(sm.state)
}

// Version returns the current state version.
func (sm *StateManager) Version() int64 {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.state.Version
}

// --- mutators -------------------------------------------------------------

// AddGPU adds a standalone GPU to the pool (used outside agent registration).
func (sm *StateManager) AddGPU(gpu *models.GPU) {
	sm.Update(func(st *State) bool {
		if _, exists := st.GPUs[gpu.ID]; !exists {
			st.Quota.TotalGPUs++
		}
		st.GPUs[gpu.ID] = gpu
		recomputeQuotaLocked(st)
		return true
	})
}

// RemoveGPU removes a GPU from the pool.
func (sm *StateManager) RemoveGPU(gpuID string) {
	sm.Update(func(st *State) bool {
		if _, exists := st.GPUs[gpuID]; !exists {
			return false
		}
		delete(st.GPUs, gpuID)
		st.Quota.TotalGPUs--
		recomputeQuotaLocked(st)
		return true
	})
}

// RegisterAgent registers (or re-registers) an agent and its GPUs. On
// re-registration the agent's previous GPUs are discarded; any task still
// running on them is failed, since a re-registering agent has lost its state.
func (sm *StateManager) RegisterAgent(agentID, address string, gpus []*models.GPU) {
	sm.Update(func(st *State) bool {
		for id, g := range st.GPUs {
			if g.NodeID != agentID {
				continue
			}
			if g.CurrentTask != nil {
				if t, ok := st.Tasks[*g.CurrentTask]; ok {
					msg := fmt.Sprintf("agent %s re-registered; task lost", agentID)
					releaseTaskLocked(st, t, models.TaskStatusFailed, &msg)
				}
			}
			delete(st.GPUs, id)
			st.Quota.TotalGPUs--
		}
		ids := make([]string, 0, len(gpus))
		for _, g := range gpus {
			g.NodeID = agentID
			g.Status = models.GPUStatusIdle
			g.CurrentTask = nil
			g.UpdatedAt = time.Now()
			st.GPUs[g.ID] = g
			st.Quota.TotalGPUs++
			ids = append(ids, g.ID)
		}
		st.Agents[agentID] = &models.Agent{
			ID:            agentID,
			Address:       address,
			GPUs:          ids,
			LastHeartbeat: time.Now(),
			Status:        models.AgentStatusOnline,
		}
		recomputeQuotaLocked(st)
		return true
	})
}

// UpdateAgentHeartbeat records a heartbeat from an agent. It does not bump the
// state version (heartbeats are frequent and not scheduler-significant).
func (sm *StateManager) UpdateAgentHeartbeat(agentID string) error {
	var err error
	sm.Update(func(st *State) bool {
		agent, ok := st.Agents[agentID]
		if !ok {
			err = fmt.Errorf("agent not found: %s", agentID)
			return false
		}
		agent.LastHeartbeat = time.Now()
		agent.Status = models.AgentStatusOnline
		return false
	})
	return err
}

// UpdateGPUTelemetry applies informational telemetry from an agent heartbeat.
// It never changes a GPU's allocation status (idle/busy/offline).
func (sm *StateManager) UpdateGPUTelemetry(reports []GPUTelemetry) {
	if len(reports) == 0 {
		return
	}
	sm.Update(func(st *State) bool {
		for _, r := range reports {
			if g, ok := st.GPUs[r.ID]; ok {
				g.Utilization = r.Utilization
				g.MemoryUsed = r.MemoryUsed
				g.UpdatedAt = time.Now()
			}
		}
		return false
	})
}

// AddTask records a new task and enqueues it by priority.
func (sm *StateManager) AddTask(task *models.Task) {
	sm.Update(func(st *State) bool {
		st.Tasks[task.ID] = task
		if task.Priority == models.PriorityHigh {
			st.HighPriorityQueue = append(st.HighPriorityQueue, task)
		} else {
			st.LowPriorityQueue = append(st.LowPriorityQueue, task)
		}
		return true
	})
}

// GetTask returns a deep copy of a task, and whether it was found.
func (sm *StateManager) GetTask(taskID string) (models.Task, bool) {
	var (
		task  models.Task
		found bool
	)
	sm.Read(func(st *State) {
		if t, ok := st.Tasks[taskID]; ok {
			task = copyTask(t)
			found = true
		}
	})
	return task, found
}

// ListTasks returns deep copies of every task.
func (sm *StateManager) ListTasks() []models.Task {
	var out []models.Task
	sm.Read(func(st *State) {
		out = make([]models.Task, 0, len(st.Tasks))
		for _, t := range st.Tasks {
			out = append(out, copyTask(t))
		}
	})
	return out
}

// CancelTask cancels a pending task. A running or finished task cannot be
// cancelled and returns ErrTaskNotPending; an unknown task returns
// ErrTaskNotFound.
func (sm *StateManager) CancelTask(taskID string) error {
	var err error
	sm.Update(func(st *State) bool {
		task, ok := st.Tasks[taskID]
		if !ok {
			err = fmt.Errorf("%w: %s", ErrTaskNotFound, taskID)
			return false
		}
		if task.Status != models.TaskStatusPending {
			err = fmt.Errorf("%w (current status: %s)", ErrTaskNotPending, task.Status)
			return false
		}
		task.Status = models.TaskStatusCancelled
		now := time.Now()
		task.FinishedAt = &now
		removeFromQueueLocked(st, task.ID)
		return true
	})
	return err
}

// ListGPUs returns deep copies of every GPU.
func (sm *StateManager) ListGPUs() []models.GPU {
	var out []models.GPU
	sm.Read(func(st *State) {
		out = make([]models.GPU, 0, len(st.GPUs))
		for _, g := range st.GPUs {
			out = append(out, copyGPU(g))
		}
	})
	return out
}

// GetQuota returns a copy of the current quota.
func (sm *StateManager) GetQuota() models.Quota {
	var q models.Quota
	sm.Read(func(st *State) { q = *st.Quota })
	return q
}

// SetQuota sets the online/batch split and recomputes the quota.
func (sm *StateManager) SetQuota(onlinePercent, batchPercent float64) {
	sm.Update(func(st *State) bool {
		st.OnlinePercent = onlinePercent
		st.BatchPercent = batchPercent
		recomputeQuotaLocked(st)
		return true
	})
}

// TakeDispatchableTasks returns deep copies of running, not-yet-dispatched
// tasks whose GPUs belong to the given agent. The tasks are NOT marked
// dispatched here — call MarkDispatched once they have been sent successfully.
func (sm *StateManager) TakeDispatchableTasks(agentID string) []models.Task {
	var out []models.Task
	sm.Read(func(st *State) {
		for _, task := range st.Tasks {
			if task.Status != models.TaskStatusRunning || task.Dispatched {
				continue
			}
			if taskBelongsToAgentLocked(st, task, agentID) {
				out = append(out, copyTask(task))
			}
		}
	})
	return out
}

// MarkDispatched marks tasks as dispatched so they are not sent again.
func (sm *StateManager) MarkDispatched(taskIDs []string) {
	if len(taskIDs) == 0 {
		return
	}
	sm.Update(func(st *State) bool {
		changed := false
		for _, id := range taskIDs {
			if t, ok := st.Tasks[id]; ok && !t.Dispatched {
				t.Dispatched = true
				changed = true
			}
		}
		return changed
	})
}

// ExpireStaleAgents marks agents whose last heartbeat is older than timeout as
// offline, takes their GPUs offline, and fails any tasks running on them. It
// returns the IDs of the agents that were expired.
func (sm *StateManager) ExpireStaleAgents(timeout time.Duration) []string {
	var expired []string
	now := time.Now()
	sm.Update(func(st *State) bool {
		for _, agent := range st.Agents {
			if agent.Status == models.AgentStatusOffline {
				continue
			}
			if now.Sub(agent.LastHeartbeat) <= timeout {
				continue
			}
			agent.Status = models.AgentStatusOffline
			expired = append(expired, agent.ID)
			for _, gpuID := range agent.GPUs {
				g, ok := st.GPUs[gpuID]
				if !ok {
					continue
				}
				if g.CurrentTask != nil {
					if t, ok := st.Tasks[*g.CurrentTask]; ok {
						msg := fmt.Sprintf("agent %s went offline", agent.ID)
						releaseTaskLocked(st, t, models.TaskStatusFailed, &msg)
					}
				}
				g.Status = models.GPUStatusOffline
				g.CurrentTask = nil
				g.Utilization = 0
				g.MemoryUsed = 0
				g.UpdatedAt = now
			}
		}
		return len(expired) > 0
	})
	return expired
}

// --- locked helpers (caller must hold the write lock) ---------------------

// recomputeQuotaLocked recomputes the online/batch quota from the GPU total.
func recomputeQuotaLocked(st *State) {
	st.Quota.OnlineQuota = int(float64(st.Quota.TotalGPUs) * st.OnlinePercent)
	st.Quota.BatchQuota = int(float64(st.Quota.TotalGPUs) * st.BatchPercent)
}

// releaseTaskLocked frees a running task's GPUs and quota and marks it
// finished. It is idempotent: a task that is not currently running is left
// untouched, which prevents double-releasing quota.
func releaseTaskLocked(st *State, task *models.Task, status models.TaskStatus, errMsg *string) {
	if task.Status != models.TaskStatusRunning {
		return
	}
	for _, gpuID := range task.AssignedGPUs {
		if g, ok := st.GPUs[gpuID]; ok && g.CurrentTask != nil && *g.CurrentTask == task.ID {
			g.Status = models.GPUStatusIdle
			g.CurrentTask = nil
			g.UpdatedAt = time.Now()
		}
	}
	if task.Priority == models.PriorityHigh {
		st.Quota.OnlineUsed -= task.GPUCount
	} else {
		st.Quota.BatchUsed -= task.GPUCount
	}
	if st.Quota.OnlineUsed < 0 {
		st.Quota.OnlineUsed = 0
	}
	if st.Quota.BatchUsed < 0 {
		st.Quota.BatchUsed = 0
	}
	task.Status = status
	now := time.Now()
	task.FinishedAt = &now
	if errMsg != nil {
		task.Error = errMsg
	}
}

// removeFromQueueLocked drops a task from both priority queues.
func removeFromQueueLocked(st *State, taskID string) {
	st.HighPriorityQueue = filterQueue(st.HighPriorityQueue, taskID)
	st.LowPriorityQueue = filterQueue(st.LowPriorityQueue, taskID)
}

func filterQueue(q []*models.Task, taskID string) []*models.Task {
	out := q[:0]
	for _, t := range q {
		if t.ID != taskID {
			out = append(out, t)
		}
	}
	return out
}

// taskBelongsToAgentLocked reports whether any of the task's GPUs are on agent.
func taskBelongsToAgentLocked(st *State, task *models.Task, agentID string) bool {
	for _, gpuID := range task.AssignedGPUs {
		if g, ok := st.GPUs[gpuID]; ok && g.NodeID == agentID {
			return true
		}
	}
	return false
}

// copyTask returns a deep copy of a task safe to hand out beyond the lock.
func copyTask(t *models.Task) models.Task {
	c := *t
	if t.GPUModel != nil {
		v := *t.GPUModel
		c.GPUModel = &v
	}
	if t.StartedAt != nil {
		v := *t.StartedAt
		c.StartedAt = &v
	}
	if t.FinishedAt != nil {
		v := *t.FinishedAt
		c.FinishedAt = &v
	}
	if t.Error != nil {
		v := *t.Error
		c.Error = &v
	}
	if t.Env != nil {
		c.Env = make(map[string]string, len(t.Env))
		for k, v := range t.Env {
			c.Env[k] = v
		}
	}
	if t.AssignedGPUs != nil {
		c.AssignedGPUs = append([]string(nil), t.AssignedGPUs...)
	}
	return c
}

// copyGPU returns a deep copy of a GPU safe to hand out beyond the lock.
func copyGPU(g *models.GPU) models.GPU {
	c := *g
	if g.CurrentTask != nil {
		v := *g.CurrentTask
		c.CurrentTask = &v
	}
	return c
}

// --- snapshots & replication ---------------------------------------------

// SaveSnapshot atomically writes the current state to disk as JSON.
func (sm *StateManager) SaveSnapshot() error {
	sm.mu.RLock()
	data, err := json.MarshalIndent(sm.state, "", "  ")
	sm.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("failed to marshal state: %w", err)
	}

	if err := os.MkdirAll(sm.snapshotDir, 0o755); err != nil {
		return fmt.Errorf("failed to create snapshot directory: %w", err)
	}

	snapshotFile := filepath.Join(sm.snapshotDir, "state.json")
	tempFile := snapshotFile + ".tmp"
	if err := os.WriteFile(tempFile, data, 0o644); err != nil {
		return fmt.Errorf("failed to write snapshot: %w", err)
	}
	if err := os.Rename(tempFile, snapshotFile); err != nil {
		return fmt.Errorf("failed to rename snapshot: %w", err)
	}
	return nil
}

// LoadSnapshot loads state from disk. A missing snapshot is not an error.
func (sm *StateManager) LoadSnapshot() error {
	snapshotFile := filepath.Join(sm.snapshotDir, "state.json")
	data, err := os.ReadFile(snapshotFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read snapshot: %w", err)
	}

	var loaded State
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("failed to unmarshal state: %w", err)
	}
	normalizeState(&loaded)

	sm.mu.Lock()
	sm.state = &loaded
	sm.mu.Unlock()
	return nil
}

// ExportState returns the current state serialized as JSON together with its
// version, for replication to a standby.
func (sm *StateManager) ExportState() ([]byte, int64, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	data, err := json.Marshal(sm.state)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to marshal state: %w", err)
	}
	return data, sm.state.Version, nil
}

// ApplyReplicatedState replaces the entire state with a JSON snapshot received
// from the active master. A snapshot older than the current state is ignored.
func (sm *StateManager) ApplyReplicatedState(data []byte) error {
	var loaded State
	if err := json.Unmarshal(data, &loaded); err != nil {
		return fmt.Errorf("failed to unmarshal replicated state: %w", err)
	}
	normalizeState(&loaded)

	sm.mu.Lock()
	defer sm.mu.Unlock()
	if loaded.Version < sm.state.Version {
		return nil
	}
	sm.state = &loaded
	return nil
}

// normalizeState restores invariants that a JSON round-trip cannot preserve:
// non-nil maps, and queue entries pointing at the canonical task objects.
func normalizeState(st *State) {
	if st.GPUs == nil {
		st.GPUs = make(map[string]*models.GPU)
	}
	if st.Tasks == nil {
		st.Tasks = make(map[string]*models.Task)
	}
	if st.Agents == nil {
		st.Agents = make(map[string]*models.Agent)
	}
	if st.Quota == nil {
		st.Quota = &models.Quota{}
	}
	st.HighPriorityQueue = canonicalizeQueue(st.HighPriorityQueue, st.Tasks)
	st.LowPriorityQueue = canonicalizeQueue(st.LowPriorityQueue, st.Tasks)
}

// canonicalizeQueue re-points queue entries at the canonical task objects in
// the Tasks map (JSON unmarshal produces distinct objects) and keeps only the
// tasks that are still pending.
func canonicalizeQueue(q []*models.Task, tasks map[string]*models.Task) []*models.Task {
	out := make([]*models.Task, 0, len(q))
	for _, t := range q {
		if t == nil {
			continue
		}
		canonical, ok := tasks[t.ID]
		if !ok {
			canonical = t
			tasks[t.ID] = t
		}
		if canonical.Status == models.TaskStatusPending {
			out = append(out, canonical)
		}
	}
	return out
}

// StartPeriodicSnapshot saves a snapshot every interval until Stop is called.
func (sm *StateManager) StartPeriodicSnapshot(interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	go func() {
		for {
			select {
			case <-ticker.C:
				if err := sm.SaveSnapshot(); err != nil {
					sm.logger.Error("failed to save snapshot", zap.Error(err))
				}
			case <-sm.stopChan:
				ticker.Stop()
				return
			}
		}
	}()
}

// Stop stops periodic snapshots and writes a final snapshot.
func (sm *StateManager) Stop() {
	close(sm.stopChan)
	if err := sm.SaveSnapshot(); err != nil {
		sm.logger.Error("failed to save final snapshot", zap.Error(err))
	}
}
