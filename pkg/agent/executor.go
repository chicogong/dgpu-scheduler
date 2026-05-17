package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/chicogong/dgpu-scheduler/pkg/logger"
	"github.com/chicogong/dgpu-scheduler/pkg/models"
	"go.uber.org/zap"
)

// TaskExecutor executes tasks on the agent.
type TaskExecutor struct {
	method       string
	workDir      string
	dockerImage  string
	logger       *logger.Logger
	runningTasks sync.Map // task_id -> *exec.Cmd
	taskResults  chan TaskResult
}

// TaskResult represents the result of a task execution.
type TaskResult struct {
	TaskID string
	Status string
	Error  string
}

// NewTaskExecutor creates a new task executor. dockerImage is the default image
// used for docker execution.
func NewTaskExecutor(method, workDir, dockerImage string, log *logger.Logger) *TaskExecutor {
	return &TaskExecutor{
		method:      method,
		workDir:     workDir,
		dockerImage: dockerImage,
		logger:      log,
		taskResults: make(chan TaskResult, 100),
	}
}

// dockerContainerName returns the deterministic container name for a task so it
// can be stopped/removed later.
func dockerContainerName(taskID string) string {
	return "dgpu-" + taskID
}

// parseDeviceIndices extracts device indices from GPU IDs. The GPU ID format is
// "<nodeID>-gpu-<index>"; the index is at position 3 after splitting on "-".
// IDs that do not match are skipped. This is a pure helper for unit testing.
func parseDeviceIndices(gpuIDs []string) []string {
	indices := make([]string, 0, len(gpuIDs))
	for _, gpuID := range gpuIDs {
		parts := strings.Split(gpuID, "-")
		if len(parts) >= 4 {
			indices = append(indices, parts[3])
		}
	}
	return indices
}

// containerVisibleDevices returns the CUDA_VISIBLE_DEVICES value to use inside a
// container started with "--gpus device=...". Such a container renumbers its
// GPUs to 0..N-1, so this returns "0,1,...,N-1" for n GPUs.
func containerVisibleDevices(n int) string {
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		ids[i] = strconv.Itoa(i)
	}
	return strings.Join(ids, ",")
}

// buildDockerArgs builds the argument list for "docker run". It is a pure
// function so the generated command line can be unit-tested.
//
// When deviceIndices is non-empty it adds "--gpus device=<i,j,...>" and sets
// CUDA_VISIBLE_DEVICES to the renumbered 0..N-1 range; otherwise both are
// omitted. env entries are appended as "-e KEY=VALUE" sorted by key for
// deterministic output, and command is split on whitespace into trailing args.
func buildDockerArgs(image, containerName string, deviceIndices []string, env map[string]string, command string) []string {
	args := []string{"run", "--rm", "--name", containerName}

	if len(deviceIndices) > 0 {
		args = append(args, "--gpus", fmt.Sprintf("device=%s", strings.Join(deviceIndices, ",")))
		args = append(args, "-e", fmt.Sprintf("CUDA_VISIBLE_DEVICES=%s", containerVisibleDevices(len(deviceIndices))))
	}

	// Sort env keys so the argument list is deterministic.
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, env[k]))
	}

	args = append(args, image)
	args = append(args, strings.Fields(command)...)
	return args
}

// ExecuteTask executes a task. It reports the final outcome of every task
// exactly once via the results channel, including tasks that fail to start.
// The returned error is advisory and intended only for logging.
func (e *TaskExecutor) ExecuteTask(ctx context.Context, task *models.Task, gpuIDs []string) error {
	e.logger.Info("Executing task",
		zap.String("task_id", task.ID),
		zap.String("command", task.Command),
		zap.Strings("gpu_ids", gpuIDs),
	)

	// Create work directory if needed.
	if err := os.MkdirAll(e.workDir, 0755); err != nil {
		err = fmt.Errorf("failed to create work directory: %w", err)
		e.reportStartFailure(task.ID, err)
		return err
	}

	switch e.method {
	case "process":
		return e.executeAsProcess(ctx, task, gpuIDs)
	case "docker":
		return e.executeAsDocker(ctx, task, gpuIDs)
	default:
		err := fmt.Errorf("unsupported execution method: %s", e.method)
		e.reportStartFailure(task.ID, err)
		return err
	}
}

// reportStartFailure pushes exactly one failed TaskResult for a task that could
// not be started.
func (e *TaskExecutor) reportStartFailure(taskID string, err error) {
	e.logger.Error("Failed to start task",
		zap.String("task_id", taskID),
		zap.Error(err),
	)
	e.taskResults <- TaskResult{
		TaskID: taskID,
		Status: "failed",
		Error:  err.Error(),
	}
}

// monitor waits for a started command to finish and pushes exactly one
// TaskResult describing the outcome. cleanup, if non-nil, runs after Wait.
func (e *TaskExecutor) monitor(taskID string, cmd *exec.Cmd, cleanup func()) {
	defer e.runningTasks.Delete(taskID)

	err := cmd.Wait()
	if cleanup != nil {
		cleanup()
	}

	status := "success"
	errorMsg := ""
	if err != nil {
		status = "failed"
		errorMsg = err.Error()
		e.logger.Error("Task failed",
			zap.String("task_id", taskID),
			zap.Error(err),
		)
	} else {
		e.logger.Info("Task completed successfully",
			zap.String("task_id", taskID),
		)
	}

	e.taskResults <- TaskResult{
		TaskID: taskID,
		Status: status,
		Error:  errorMsg,
	}
}

// executeAsProcess executes a task as a local process.
func (e *TaskExecutor) executeAsProcess(ctx context.Context, task *models.Task, gpuIDs []string) error {
	parts := strings.Fields(task.Command)
	if len(parts) == 0 {
		err := fmt.Errorf("empty command")
		e.reportStartFailure(task.ID, err)
		return err
	}

	cmd := exec.CommandContext(ctx, parts[0], parts[1:]...)
	cmd.Dir = e.workDir

	// Build environment: inherited env + CUDA_VISIBLE_DEVICES + task env.
	cmd.Env = os.Environ()
	deviceIndices := parseDeviceIndices(gpuIDs)
	cmd.Env = append(cmd.Env, fmt.Sprintf("CUDA_VISIBLE_DEVICES=%s", strings.Join(deviceIndices, ",")))
	for key, value := range task.Env {
		cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", key, value))
	}

	logFile := fmt.Sprintf("%s/%s.log", e.workDir, task.ID)
	logWriter, err := os.Create(logFile)
	if err != nil {
		err = fmt.Errorf("failed to create log file: %w", err)
		e.reportStartFailure(task.ID, err)
		return err
	}
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter

	e.runningTasks.Store(task.ID, cmd)

	if err := cmd.Start(); err != nil {
		_ = logWriter.Close()
		e.runningTasks.Delete(task.ID)
		err = fmt.Errorf("failed to start process: %w", err)
		e.reportStartFailure(task.ID, err)
		return err
	}

	e.logger.Info("Task started",
		zap.String("task_id", task.ID),
		zap.Int("pid", cmd.Process.Pid),
	)

	go e.monitor(task.ID, cmd, func() { _ = logWriter.Close() })
	return nil
}

// executeAsDocker executes a task inside a Docker container via the docker CLI.
func (e *TaskExecutor) executeAsDocker(ctx context.Context, task *models.Task, gpuIDs []string) error {
	if strings.TrimSpace(task.Command) == "" {
		err := fmt.Errorf("empty command")
		e.reportStartFailure(task.ID, err)
		return err
	}
	if e.dockerImage == "" {
		err := fmt.Errorf("no docker image configured")
		e.reportStartFailure(task.ID, err)
		return err
	}

	containerName := dockerContainerName(task.ID)
	deviceIndices := parseDeviceIndices(gpuIDs)
	args := buildDockerArgs(e.dockerImage, containerName, deviceIndices, task.Env, task.Command)

	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = e.workDir

	logFile := fmt.Sprintf("%s/%s.log", e.workDir, task.ID)
	logWriter, err := os.Create(logFile)
	if err != nil {
		err = fmt.Errorf("failed to create log file: %w", err)
		e.reportStartFailure(task.ID, err)
		return err
	}
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter

	e.runningTasks.Store(task.ID, cmd)

	if err := cmd.Start(); err != nil {
		_ = logWriter.Close()
		e.runningTasks.Delete(task.ID)
		err = fmt.Errorf("failed to start docker container: %w", err)
		e.reportStartFailure(task.ID, err)
		return err
	}

	e.logger.Info("Docker task started",
		zap.String("task_id", task.ID),
		zap.String("container", containerName),
		zap.String("image", e.dockerImage),
	)

	go e.monitor(task.ID, cmd, func() { _ = logWriter.Close() })
	return nil
}

// GetTaskResults returns the task results channel.
func (e *TaskExecutor) GetTaskResults() <-chan TaskResult {
	return e.taskResults
}

// StopTask stops a running task. For docker tasks it also best-effort removes
// the container in case the process is wedged.
func (e *TaskExecutor) StopTask(taskID string) error {
	val, exists := e.runningTasks.Load(taskID)
	if !exists {
		return fmt.Errorf("task not found: %s", taskID)
	}

	cmd := val.(*exec.Cmd)
	var killErr error
	if cmd.Process != nil {
		if err := cmd.Process.Kill(); err != nil {
			killErr = fmt.Errorf("failed to kill task: %w", err)
		} else {
			e.logger.Info("Task stopped", zap.String("task_id", taskID))
		}
	}

	if e.method == "docker" {
		// Best-effort container removal; the container may already be gone.
		rmCmd := exec.Command("docker", "rm", "-f", dockerContainerName(taskID))
		if err := rmCmd.Run(); err != nil {
			e.logger.Debug("Failed to remove docker container",
				zap.String("task_id", taskID),
				zap.Error(err),
			)
		}
	}

	return killErr
}

// GetRunningTasks returns the list of running task IDs.
func (e *TaskExecutor) GetRunningTasks() []string {
	tasks := make([]string, 0)
	e.runningTasks.Range(func(key, value interface{}) bool {
		tasks = append(tasks, key.(string))
		return true
	})
	return tasks
}
