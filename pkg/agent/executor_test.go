package agent

import (
	"context"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

func agentTestLogger(t *testing.T) *logger.Logger {
	t.Helper()
	l, err := logger.New(logger.Config{Level: "error", Format: "json", Output: "stderr"})
	if err != nil {
		t.Fatalf("logger.New: %v", err)
	}
	return l
}

// waitResult reads one TaskResult from the executor or fails after a timeout.
func waitResult(t *testing.T, e *TaskExecutor) TaskResult {
	t.Helper()
	select {
	case r := <-e.GetTaskResults():
		return r
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for a task result")
		return TaskResult{}
	}
}

func TestExecuteProcess_Success(t *testing.T) {
	e := NewTaskExecutor("process", t.TempDir(), "", agentTestLogger(t))
	task := &models.Task{ID: "ok", Command: "echo hello", Status: models.TaskStatusRunning}
	if err := e.ExecuteTask(context.Background(), task, []string{"node-1-gpu-0"}); err != nil {
		t.Fatalf("ExecuteTask returned error: %v", err)
	}
	r := waitResult(t, e)
	if r.TaskID != "ok" || r.Status != "success" {
		t.Errorf("result = %+v, want {ok success}", r)
	}
}

func TestExecuteProcess_NonZeroExit(t *testing.T) {
	e := NewTaskExecutor("process", t.TempDir(), "", agentTestLogger(t))
	task := &models.Task{ID: "bad", Command: "false", Status: models.TaskStatusRunning}
	_ = e.ExecuteTask(context.Background(), task, nil)
	r := waitResult(t, e)
	if r.TaskID != "bad" || r.Status != "failed" {
		t.Errorf("result = %+v, want {bad failed}", r)
	}
}

func TestExecuteProcess_StartFailure(t *testing.T) {
	e := NewTaskExecutor("process", t.TempDir(), "", agentTestLogger(t))
	task := &models.Task{ID: "nostart", Command: "this-binary-does-not-exist-zzz", Status: models.TaskStatusRunning}
	if err := e.ExecuteTask(context.Background(), task, nil); err == nil {
		t.Error("ExecuteTask should return an error when the process cannot start")
	}
	r := waitResult(t, e)
	if r.TaskID != "nostart" || r.Status != "failed" {
		t.Errorf("result = %+v, want {nostart failed}", r)
	}
}

func TestExecuteTask_EmptyCommand(t *testing.T) {
	e := NewTaskExecutor("process", t.TempDir(), "", agentTestLogger(t))
	task := &models.Task{ID: "empty", Command: "   ", Status: models.TaskStatusRunning}
	_ = e.ExecuteTask(context.Background(), task, nil)
	if r := waitResult(t, e); r.Status != "failed" {
		t.Errorf("empty command: status = %q, want failed", r.Status)
	}
}

func TestExecuteTask_UnsupportedMethod(t *testing.T) {
	e := NewTaskExecutor("kubernetes", t.TempDir(), "", agentTestLogger(t))
	task := &models.Task{ID: "k8s", Command: "echo hi", Status: models.TaskStatusRunning}
	if err := e.ExecuteTask(context.Background(), task, nil); err == nil {
		t.Error("unsupported execution method should return an error")
	}
	if r := waitResult(t, e); r.Status != "failed" {
		t.Errorf("unsupported method: status = %q, want failed", r.Status)
	}
}

func TestExecuteDocker_NoImage(t *testing.T) {
	e := NewTaskExecutor("docker", t.TempDir(), "", agentTestLogger(t)) // empty image
	task := &models.Task{ID: "noimg", Command: "echo hi", Status: models.TaskStatusRunning}
	if err := e.ExecuteTask(context.Background(), task, nil); err == nil {
		t.Error("docker execution with no image configured should return an error")
	}
	if r := waitResult(t, e); r.Status != "failed" {
		t.Errorf("docker no-image: status = %q, want failed", r.Status)
	}
}

func TestStopTask(t *testing.T) {
	e := NewTaskExecutor("process", t.TempDir(), "", agentTestLogger(t))
	task := &models.Task{ID: "long", Command: "sleep 30", Status: models.TaskStatusRunning}
	if err := e.ExecuteTask(context.Background(), task, nil); err != nil {
		t.Fatalf("ExecuteTask: %v", err)
	}

	if got := e.GetRunningTasks(); len(got) != 1 || got[0] != "long" {
		t.Fatalf("GetRunningTasks = %v, want [long]", got)
	}

	if err := e.StopTask("long"); err != nil {
		t.Errorf("StopTask: %v", err)
	}
	if r := waitResult(t, e); r.TaskID != "long" || r.Status != "failed" {
		t.Errorf("stopped task result = %+v, want {long failed}", r)
	}
	if err := e.StopTask("does-not-exist"); err == nil {
		t.Error("StopTask of an unknown task should return an error")
	}
}
