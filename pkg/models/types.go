package models

import "time"

// GPUStatus represents the status of a GPU
type GPUStatus string

const (
	GPUStatusIdle    GPUStatus = "idle"
	GPUStatusBusy    GPUStatus = "busy"
	GPUStatusOffline GPUStatus = "offline"
)

// GPU represents a GPU resource.
//
// Status (idle/busy/offline) is owned exclusively by the scheduler: it is set
// by allocation, release, and agent-expiry. Agent heartbeats only update the
// informational telemetry fields below — they never change Status.
type GPU struct {
	ID          string    `json:"id"`
	NodeID      string    `json:"node_id"`
	DeviceIndex int       `json:"device_index"`
	Model       string    `json:"model"`
	Memory      int64     `json:"memory"`
	Status      GPUStatus `json:"status"`
	CurrentTask *string   `json:"current_task,omitempty"`
	// Utilization and MemoryUsed are telemetry reported by the agent
	// heartbeat. They are informational and do not affect scheduling.
	Utilization float32   `json:"utilization"`
	MemoryUsed  int64     `json:"memory_used"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Priority represents task priority
type Priority string

const (
	PriorityHigh Priority = "high"
	PriorityLow  Priority = "low"
)

// TaskStatus represents the status of a task
type TaskStatus string

const (
	TaskStatusPending   TaskStatus = "pending"
	TaskStatusRunning   TaskStatus = "running"
	TaskStatusSuccess   TaskStatus = "success"
	TaskStatusFailed    TaskStatus = "failed"
	TaskStatusCancelled TaskStatus = "cancelled"
)

// Task represents a scheduling task
type Task struct {
	ID       string            `json:"id"`
	Priority Priority          `json:"priority"`
	GPUCount int               `json:"gpu_count"`
	GPUModel *string           `json:"gpu_model,omitempty"`
	Command  string            `json:"command"`
	Env      map[string]string `json:"env,omitempty"`
	Status   TaskStatus        `json:"status"`
	// Dispatched is true once the task has been sent to its agent for
	// execution. It guards against re-dispatching the same task on every
	// heartbeat.
	Dispatched   bool       `json:"dispatched,omitempty"`
	AssignedGPUs []string   `json:"assigned_gpus,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
	Error        *string    `json:"error,omitempty"`
}

// AgentStatus represents the status of an agent
type AgentStatus string

const (
	AgentStatusOnline  AgentStatus = "online"
	AgentStatusOffline AgentStatus = "offline"
)

// Agent represents a GPU node agent.
//
// GPUs holds the IDs of the GPUs owned by this agent. The authoritative GPU
// objects live in the scheduler's GPU pool, keyed by ID.
type Agent struct {
	ID            string      `json:"id"`
	Address       string      `json:"address"`
	GPUs          []string    `json:"gpus"`
	LastHeartbeat time.Time   `json:"last_heartbeat"`
	Status        AgentStatus `json:"status"`
}

// Quota represents resource quota configuration
type Quota struct {
	TotalGPUs   int `json:"total_gpus"`
	OnlineQuota int `json:"online_quota"`
	BatchQuota  int `json:"batch_quota"`
	OnlineUsed  int `json:"online_used"`
	BatchUsed   int `json:"batch_used"`
}
