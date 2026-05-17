package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"github.com/chicogong/dgpu-scheduler/pkg/scheduler"
	"go.uber.org/zap"
)

// RESTServer implements the REST API server.
type RESTServer struct {
	state  *scheduler.StateManager
	engine *scheduler.Engine
	logger *logger.Logger
	server *http.Server
}

// NewRESTServer creates a new REST API server.
func NewRESTServer(
	state *scheduler.StateManager,
	engine *scheduler.Engine,
	log *logger.Logger,
) *RESTServer {
	return &RESTServer{
		state:  state,
		engine: engine,
		logger: log,
	}
}

// Start starts the REST API server.
func (s *RESTServer) Start(address string) error {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/v1/tasks", s.handleTasks)
	mux.HandleFunc("/api/v1/tasks/", s.handleTaskByID)
	mux.HandleFunc("/api/v1/gpus", s.handleGPUs)
	mux.HandleFunc("/api/v1/quota", s.handleQuota)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/metrics", s.handleMetrics)

	s.server = &http.Server{
		Addr:              address,
		Handler:           s.corsMiddleware(s.loggingMiddleware(mux)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	s.logger.Info("REST API server starting", zap.String("address", address))

	go func() {
		if err := s.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			s.logger.Error("REST API server failed", zap.Error(err))
		}
	}()

	return nil
}

// Stop gracefully shuts down the REST API server, waiting for in-flight
// requests to finish until ctx is done.
func (s *RESTServer) Stop(ctx context.Context) error {
	if s.server == nil {
		return nil
	}
	return s.server.Shutdown(ctx)
}

// handleTasks handles task creation and listing.
func (s *RESTServer) handleTasks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.createTask(w, r)
	case http.MethodGet:
		s.listTasks(w, r)
	default:
		s.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// createTask creates a new task.
func (s *RESTServer) createTask(w http.ResponseWriter, r *http.Request) {
	if !s.engine.IsActive() {
		s.sendError(w, http.StatusServiceUnavailable, "This scheduler is not the active master")
		return
	}

	var req struct {
		Priority string            `json:"priority"`
		GPUCount int               `json:"gpu_count"`
		GPUModel *string           `json:"gpu_model,omitempty"`
		Command  string            `json:"command"`
		Env      map[string]string `json:"env,omitempty"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.Command == "" {
		s.sendError(w, http.StatusBadRequest, "Command is required")
		return
	}
	if req.GPUCount <= 0 {
		s.sendError(w, http.StatusBadRequest, "GPU count must be positive")
		return
	}

	priority := models.Priority(req.Priority)
	if priority != models.PriorityHigh && priority != models.PriorityLow {
		s.sendError(w, http.StatusBadRequest, "Priority must be 'high' or 'low'")
		return
	}

	task := &models.Task{
		ID:        generateTaskID(),
		Priority:  priority,
		GPUCount:  req.GPUCount,
		GPUModel:  req.GPUModel,
		Command:   req.Command,
		Env:       req.Env,
		Status:    models.TaskStatusPending,
		CreatedAt: time.Now(),
	}

	s.state.AddTask(task)
	s.engine.TriggerSchedule()

	s.logger.Info("Task created",
		zap.String("task_id", task.ID),
		zap.String("priority", string(task.Priority)),
	)

	s.sendJSON(w, http.StatusCreated, map[string]interface{}{
		"task_id":    task.ID,
		"status":     task.Status,
		"created_at": task.CreatedAt,
	})
}

// listTasks lists all tasks.
func (s *RESTServer) listTasks(w http.ResponseWriter, r *http.Request) {
	tasks := s.state.ListTasks()
	s.sendJSON(w, http.StatusOK, map[string]interface{}{
		"tasks": tasks,
		"total": len(tasks),
	})
}

// handleTaskByID handles task operations by ID.
func (s *RESTServer) handleTaskByID(w http.ResponseWriter, r *http.Request) {
	taskID := r.URL.Path[len("/api/v1/tasks/"):]
	if taskID == "" {
		s.sendError(w, http.StatusBadRequest, "Task ID is required")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.getTask(w, r, taskID)
	case http.MethodDelete:
		s.deleteTask(w, r, taskID)
	default:
		s.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// getTask gets a task by ID.
func (s *RESTServer) getTask(w http.ResponseWriter, r *http.Request, taskID string) {
	task, ok := s.state.GetTask(taskID)
	if !ok {
		s.sendError(w, http.StatusNotFound, "Task not found")
		return
	}
	s.sendJSON(w, http.StatusOK, task)
}

// deleteTask cancels a pending task.
func (s *RESTServer) deleteTask(w http.ResponseWriter, r *http.Request, taskID string) {
	if !s.engine.IsActive() {
		s.sendError(w, http.StatusServiceUnavailable, "This scheduler is not the active master")
		return
	}

	err := s.state.CancelTask(taskID)
	switch {
	case err == nil:
		s.logger.Info("Task cancelled", zap.String("task_id", taskID))
		s.sendJSON(w, http.StatusOK, map[string]string{
			"message": "Task cancelled",
			"task_id": taskID,
		})
	case errors.Is(err, scheduler.ErrTaskNotFound):
		s.sendError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, scheduler.ErrTaskNotPending):
		s.sendError(w, http.StatusConflict, err.Error())
	default:
		s.sendError(w, http.StatusInternalServerError, err.Error())
	}
}

// handleGPUs handles GPU listing.
func (s *RESTServer) handleGPUs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	gpus := s.state.ListGPUs()
	var idle, busy, offline int
	for i := range gpus {
		switch gpus[i].Status {
		case models.GPUStatusIdle:
			idle++
		case models.GPUStatusBusy:
			busy++
		case models.GPUStatusOffline:
			offline++
		}
	}

	s.sendJSON(w, http.StatusOK, map[string]interface{}{
		"total":   len(gpus),
		"idle":    idle,
		"busy":    busy,
		"offline": offline,
		"gpus":    gpus,
	})
}

// handleQuota handles quota operations.
func (s *RESTServer) handleQuota(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.getQuota(w, r)
	case http.MethodPut:
		s.updateQuota(w, r)
	default:
		s.sendError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// getQuota gets current quota.
func (s *RESTServer) getQuota(w http.ResponseWriter, r *http.Request) {
	quota := s.state.GetQuota()
	s.sendJSON(w, http.StatusOK, map[string]interface{}{
		"total_gpus": quota.TotalGPUs,
		"online": map[string]int{
			"quota":     quota.OnlineQuota,
			"used":      quota.OnlineUsed,
			"available": quota.OnlineQuota - quota.OnlineUsed,
		},
		"batch": map[string]int{
			"quota":     quota.BatchQuota,
			"used":      quota.BatchUsed,
			"available": quota.BatchQuota - quota.BatchUsed,
		},
	})
}

// updateQuota updates the quota configuration.
func (s *RESTServer) updateQuota(w http.ResponseWriter, r *http.Request) {
	if !s.engine.IsActive() {
		s.sendError(w, http.StatusServiceUnavailable, "This scheduler is not the active master")
		return
	}

	var req struct {
		OnlinePercent float64 `json:"online_percent"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.sendError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if req.OnlinePercent < 0 || req.OnlinePercent > 1 {
		s.sendError(w, http.StatusBadRequest, "Online percent must be between 0 and 1")
		return
	}

	s.state.SetQuota(req.OnlinePercent, 1.0-req.OnlinePercent)
	s.engine.TriggerSchedule()

	s.sendJSON(w, http.StatusOK, map[string]string{
		"message": "Quota updated",
	})
}

// handleHealth handles health checks.
func (s *RESTServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.sendJSON(w, http.StatusOK, map[string]interface{}{
		"status": "healthy",
		"master": s.engine.IsActive(),
	})
}

// loggingMiddleware logs all requests.
func (s *RESTServer) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		s.logger.Info("HTTP request",
			zap.String("method", r.Method),
			zap.String("path", r.URL.Path),
			zap.Duration("duration", time.Since(start)),
		)
	})
}

// corsMiddleware adds CORS headers.
func (s *RESTServer) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// sendJSON sends a JSON response.
func (s *RESTServer) sendJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// sendError sends an error response.
func (s *RESTServer) sendError(w http.ResponseWriter, status int, message string) {
	s.sendJSON(w, status, map[string]string{"error": message})
}

// generateTaskID generates a unique task ID.
func generateTaskID() string {
	return fmt.Sprintf("task-%d", time.Now().UnixNano())
}
