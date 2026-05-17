package scheduler

import "github.com/chicogong/dgpu-scheduler/pkg/models"

// Metrics is a point-in-time snapshot of scheduler counts, intended for
// monitoring (e.g. Prometheus scraping).
type Metrics struct {
	StateVersion int64

	GPUsIdle    int
	GPUsBusy    int
	GPUsOffline int

	TasksPending   int
	TasksRunning   int
	TasksSuccess   int
	TasksFailed    int
	TasksCancelled int

	QueueHigh int
	QueueLow  int

	AgentsOnline  int
	AgentsOffline int

	QuotaOnlineLimit int
	QuotaOnlineUsed  int
	QuotaBatchLimit  int
	QuotaBatchUsed   int
}

// Metrics returns a consistent snapshot of scheduler counts, taken under the
// read lock.
func (sm *StateManager) Metrics() Metrics {
	var m Metrics
	sm.Read(func(st *State) {
		for _, g := range st.GPUs {
			switch g.Status {
			case models.GPUStatusIdle:
				m.GPUsIdle++
			case models.GPUStatusBusy:
				m.GPUsBusy++
			case models.GPUStatusOffline:
				m.GPUsOffline++
			}
		}
		for _, t := range st.Tasks {
			switch t.Status {
			case models.TaskStatusPending:
				m.TasksPending++
			case models.TaskStatusRunning:
				m.TasksRunning++
			case models.TaskStatusSuccess:
				m.TasksSuccess++
			case models.TaskStatusFailed:
				m.TasksFailed++
			case models.TaskStatusCancelled:
				m.TasksCancelled++
			}
		}
		m.QueueHigh = len(st.HighPriorityQueue)
		m.QueueLow = len(st.LowPriorityQueue)
		for _, a := range st.Agents {
			switch a.Status {
			case models.AgentStatusOnline:
				m.AgentsOnline++
			case models.AgentStatusOffline:
				m.AgentsOffline++
			}
		}
		m.QuotaOnlineLimit = st.Quota.OnlineQuota
		m.QuotaOnlineUsed = st.Quota.OnlineUsed
		m.QuotaBatchLimit = st.Quota.BatchQuota
		m.QuotaBatchUsed = st.Quota.BatchUsed
		m.StateVersion = st.Version
	})
	return m
}
