package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
)

func TestFormatMetrics(t *testing.T) {
	m := scheduler.Metrics{
		StateVersion:     7,
		GPUsIdle:         3,
		GPUsBusy:         1,
		TasksPending:     2,
		TasksRunning:     1,
		TasksSuccess:     5,
		QueueHigh:        2,
		AgentsOnline:     4,
		AgentsOffline:    1,
		QuotaOnlineLimit: 7,
		QuotaOnlineUsed:  1,
		QuotaBatchLimit:  3,
	}
	out := formatMetrics(m, true)

	want := []string{
		"# TYPE dgpu_scheduler_active gauge",
		"dgpu_scheduler_active 1",
		"dgpu_state_version 7",
		`dgpu_gpus{state="idle"} 3`,
		`dgpu_gpus{state="busy"} 1`,
		`dgpu_tasks{status="running"} 1`,
		`dgpu_tasks{status="success"} 5`,
		`dgpu_queue_depth{priority="high"} 2`,
		`dgpu_agents{state="offline"} 1`,
		`dgpu_quota_limit{pool="online"} 7`,
		`dgpu_quota_used{pool="batch"} 0`,
	}
	for _, line := range want {
		if !strings.Contains(out, line) {
			t.Errorf("metrics output is missing %q\n--- got ---\n%s", line, out)
		}
	}

	// A standby reports active=0.
	if !strings.Contains(formatMetrics(m, false), "dgpu_scheduler_active 0") {
		t.Error("standby should report dgpu_scheduler_active 0")
	}
	// Every metric family declares both HELP and TYPE.
	if h, ty := strings.Count(out, "# HELP "), strings.Count(out, "# TYPE "); h != ty {
		t.Errorf("# HELP count (%d) != # TYPE count (%d)", h, ty)
	}
}

func TestHandleMetricsEndpoint(t *testing.T) {
	s, sm, _ := newTestREST(t)
	sm.AddGPU(&models.GPU{ID: "g0", Model: "V100", Status: models.GPUStatusIdle})

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	s.handleMetrics(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain...", ct)
	}
	if body := w.Body.String(); !strings.Contains(body, `dgpu_gpus{state="idle"} 1`) {
		t.Errorf("metrics body missing the registered GPU:\n%s", body)
	}

	// Non-GET is rejected.
	w = httptest.NewRecorder()
	s.handleMetrics(w, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics: status = %d, want 405", w.Code)
	}
}
