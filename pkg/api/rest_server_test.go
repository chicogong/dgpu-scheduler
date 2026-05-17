package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
)

func testAPILogger(t *testing.T) *logger.Logger {
	t.Helper()
	log, err := logger.New(logger.Config{Level: "error", Format: "json", Output: "stderr"})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	return log
}

func newTestREST(t *testing.T) (*RESTServer, *scheduler.StateManager, *scheduler.Engine) {
	t.Helper()
	log := testAPILogger(t)
	sm := scheduler.NewStateManager(t.TempDir(), log)
	eng := scheduler.NewEngine(sm, log)
	eng.SetActive(true)
	return NewRESTServer(sm, eng, log), sm, eng
}

func doJSON(t *testing.T, h http.HandlerFunc, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

func TestREST_CreateGetCancelTask(t *testing.T) {
	s, _, _ := newTestREST(t)

	w := doJSON(t, s.handleTasks, http.MethodPost, "/api/v1/tasks", map[string]interface{}{
		"priority": "high", "gpu_count": 2, "command": "train.py",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create: code %d body %s", w.Code, w.Body.String())
	}
	var created map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	id, _ := created["task_id"].(string)
	if id == "" {
		t.Fatal("create response had no task_id")
	}

	w = doJSON(t, s.handleTasks, http.MethodGet, "/api/v1/tasks", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list: code %d", w.Code)
	}

	w = doJSON(t, s.handleTaskByID, http.MethodGet, "/api/v1/tasks/"+id, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get: code %d", w.Code)
	}

	// The task is pending (no GPUs registered), so it can be cancelled.
	w = doJSON(t, s.handleTaskByID, http.MethodDelete, "/api/v1/tasks/"+id, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("cancel: code %d body %s", w.Code, w.Body.String())
	}

	w = doJSON(t, s.handleTaskByID, http.MethodGet, "/api/v1/tasks/missing", nil)
	if w.Code != http.StatusNotFound {
		t.Errorf("get missing: code %d, want 404", w.Code)
	}
}

func TestREST_CreateTaskValidation(t *testing.T) {
	s, _, _ := newTestREST(t)
	tests := []struct {
		name string
		body map[string]interface{}
	}{
		{"missing command", map[string]interface{}{"priority": "high", "gpu_count": 1}},
		{"zero gpu count", map[string]interface{}{"priority": "high", "gpu_count": 0, "command": "x"}},
		{"bad priority", map[string]interface{}{"priority": "urgent", "gpu_count": 1, "command": "x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := doJSON(t, s.handleTasks, http.MethodPost, "/api/v1/tasks", tt.body)
			if w.Code != http.StatusBadRequest {
				t.Errorf("code %d, want 400", w.Code)
			}
		})
	}
}

func TestREST_WriteRejectedWhenNotMaster(t *testing.T) {
	s, _, eng := newTestREST(t)
	eng.SetActive(false)

	w := doJSON(t, s.handleTasks, http.MethodPost, "/api/v1/tasks", map[string]interface{}{
		"priority": "high", "gpu_count": 1, "command": "x",
	})
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("create on standby: code %d, want 503", w.Code)
	}
}

func TestREST_GPUsAndQuota(t *testing.T) {
	s, sm, _ := newTestREST(t)
	sm.AddGPU(&models.GPU{ID: "g0", Model: "V100", Status: models.GPUStatusIdle})
	sm.AddGPU(&models.GPU{ID: "g1", Model: "V100", Status: models.GPUStatusBusy})
	sm.SetQuota(0.7, 0.3)

	w := doJSON(t, s.handleGPUs, http.MethodGet, "/api/v1/gpus", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("gpus: code %d", w.Code)
	}
	var gpuResp struct {
		Total, Idle, Busy int
	}
	if err := json.Unmarshal(w.Body.Bytes(), &gpuResp); err != nil {
		t.Fatalf("decode gpus: %v", err)
	}
	if gpuResp.Total != 2 || gpuResp.Idle != 1 || gpuResp.Busy != 1 {
		t.Errorf("gpu counts = %+v, want total 2 idle 1 busy 1", gpuResp)
	}

	w = doJSON(t, s.handleQuota, http.MethodGet, "/api/v1/quota", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("get quota: code %d", w.Code)
	}

	w = doJSON(t, s.handleQuota, http.MethodPut, "/api/v1/quota", map[string]interface{}{
		"online_percent": 0.5,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("put quota: code %d", w.Code)
	}
	if q := sm.GetQuota(); q.OnlineQuota != 1 {
		t.Errorf("OnlineQuota = %d, want 1 (2 GPUs * 0.5)", q.OnlineQuota)
	}
}

func TestREST_Health(t *testing.T) {
	s, _, _ := newTestREST(t)
	w := doJSON(t, s.handleHealth, http.MethodGet, "/health", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("health: code %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode health: %v", err)
	}
	if resp["status"] != "healthy" {
		t.Errorf("status = %v, want healthy", resp["status"])
	}
}

func TestREST_StopWithoutStart(t *testing.T) {
	s, _, _ := newTestREST(t)
	if err := s.Stop(context.Background()); err != nil {
		t.Errorf("Stop on unstarted server: %v", err)
	}
}
