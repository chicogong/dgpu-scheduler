package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
)

// handleMetrics serves scheduler metrics in the Prometheus text exposition
// format. It is a read-only endpoint and is served by the master and the
// standby alike, so both schedulers can be scraped.
func (s *RESTServer) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(formatMetrics(s.state.Metrics(), s.engine.IsActive())))
}

// formatMetrics renders a scheduler metrics snapshot as Prometheus text
// exposition format (version 0.0.4). It is a pure function for testability.
func formatMetrics(m scheduler.Metrics, active bool) string {
	var b strings.Builder

	scalar := func(name, help string, value int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, value)
	}
	labeled := func(name, help, label string, order []string, values map[string]int) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		for _, key := range order {
			fmt.Fprintf(&b, "%s{%s=%q} %d\n", name, label, key, values[key])
		}
	}

	activeVal := int64(0)
	if active {
		activeVal = 1
	}
	scalar("dgpu_scheduler_active", "1 if this scheduler is the active master, 0 if standby.", activeVal)
	scalar("dgpu_state_version", "Version counter of the scheduler state.", m.StateVersion)

	labeled("dgpu_gpus", "Number of GPUs by state.", "state",
		[]string{"idle", "busy", "offline"},
		map[string]int{"idle": m.GPUsIdle, "busy": m.GPUsBusy, "offline": m.GPUsOffline})

	labeled("dgpu_tasks", "Number of tasks by status.", "status",
		[]string{"pending", "running", "success", "failed", "cancelled"},
		map[string]int{
			"pending":   m.TasksPending,
			"running":   m.TasksRunning,
			"success":   m.TasksSuccess,
			"failed":    m.TasksFailed,
			"cancelled": m.TasksCancelled,
		})

	labeled("dgpu_queue_depth", "Pending tasks in each priority queue.", "priority",
		[]string{"high", "low"},
		map[string]int{"high": m.QueueHigh, "low": m.QueueLow})

	labeled("dgpu_agents", "Number of agents by state.", "state",
		[]string{"online", "offline"},
		map[string]int{"online": m.AgentsOnline, "offline": m.AgentsOffline})

	labeled("dgpu_quota_limit", "GPU quota limit by pool.", "pool",
		[]string{"online", "batch"},
		map[string]int{"online": m.QuotaOnlineLimit, "batch": m.QuotaBatchLimit})

	labeled("dgpu_quota_used", "GPUs in use by pool.", "pool",
		[]string{"online", "batch"},
		map[string]int{"online": m.QuotaOnlineUsed, "batch": m.QuotaBatchUsed})

	return b.String()
}
