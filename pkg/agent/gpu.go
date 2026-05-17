package agent

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

// GPUDetector detects and monitors GPU devices.
type GPUDetector struct {
	method string
	nodeID string
}

// NewGPUDetector creates a new GPU detector.
func NewGPUDetector(method, nodeID string) *GPUDetector {
	return &GPUDetector{
		method: method,
		nodeID: nodeID,
	}
}

// GPUStatus represents GPU status for reporting.
type GPUStatus struct {
	ID          string
	Status      string
	Utilization float32
	MemoryUsed  int64
}

// DetectGPUs detects all GPUs on the node.
func (d *GPUDetector) DetectGPUs() ([]models.GPU, error) {
	switch d.method {
	case "nvml":
		return d.detectWithNVML()
	case "nvidia-smi":
		return d.detectWithNvidiaSMI()
	default:
		return nil, fmt.Errorf("unsupported detection method: %s", d.method)
	}
}

// detectWithNVML detects GPUs using the NVML library.
//
// NOTE: this is a placeholder that falls back to nvidia-smi. A production
// implementation would use github.com/NVIDIA/go-nvml.
func (d *GPUDetector) detectWithNVML() ([]models.GPU, error) {
	return d.detectWithNvidiaSMI()
}

// detectWithNvidiaSMI detects GPUs by querying the nvidia-smi command.
func (d *GPUDetector) detectWithNvidiaSMI() ([]models.GPU, error) {
	cmd := exec.Command("nvidia-smi",
		"--query-gpu=index,name,memory.total",
		"--format=csv,noheader,nounits",
	)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to run nvidia-smi: %w", err)
	}
	return parseGPUInventory(string(output), d.nodeID)
}

// parseGPUInventory parses nvidia-smi CSV output of "index, name, memory.total"
// into GPU records owned by nodeID. Malformed lines are skipped; output with no
// valid GPU line yields an error. It is a pure function for testability.
func parseGPUInventory(output, nodeID string) ([]models.GPU, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	gpus := make([]models.GPU, 0, len(lines))
	for _, line := range lines {
		parts := strings.Split(line, ",")
		if len(parts) < 3 {
			continue
		}
		index, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			continue
		}
		memory, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		if err != nil {
			continue
		}
		gpus = append(gpus, models.GPU{
			ID:          fmt.Sprintf("%s-gpu-%d", nodeID, index),
			NodeID:      nodeID,
			DeviceIndex: index,
			Model:       strings.TrimSpace(parts[1]),
			Memory:      memory,
			Status:      models.GPUStatusIdle,
			UpdatedAt:   time.Now(),
		})
	}
	if len(gpus) == 0 {
		return nil, fmt.Errorf("no GPUs detected")
	}
	return gpus, nil
}

// GetGPUStatus reads the current utilization and memory usage of each GPU.
func (d *GPUDetector) GetGPUStatus(gpus []models.GPU) ([]GPUStatus, error) {
	cmd := exec.Command("nvidia-smi",
		"--query-gpu=index,utilization.gpu,memory.used",
		"--format=csv,noheader,nounits",
	)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("failed to run nvidia-smi: %w", err)
	}
	return parseGPUStatuses(string(output), gpus), nil
}

// parseGPUStatuses parses nvidia-smi CSV output of "index, utilization, memory.used"
// and matches each row to a known GPU by device index. Rows that are malformed
// or match no known GPU are skipped. It is a pure function for testability.
func parseGPUStatuses(output string, gpus []models.GPU) []GPUStatus {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	statuses := make([]GPUStatus, 0, len(lines))
	for _, line := range lines {
		parts := strings.Split(line, ",")
		if len(parts) < 3 {
			continue
		}
		index, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil {
			continue
		}
		utilization, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 32)
		if err != nil {
			continue
		}
		memoryUsed, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		if err != nil {
			continue
		}
		gpu, ok := gpuByIndex(gpus, index)
		if !ok {
			continue
		}
		statuses = append(statuses, GPUStatus{
			ID:          gpu.ID,
			Status:      string(gpu.Status),
			Utilization: float32(utilization),
			MemoryUsed:  memoryUsed,
		})
	}
	return statuses
}

// gpuByIndex returns the GPU with the given device index.
func gpuByIndex(gpus []models.GPU, index int) (models.GPU, bool) {
	for _, gpu := range gpus {
		if gpu.DeviceIndex == index {
			return gpu, true
		}
	}
	return models.GPU{}, false
}

// CheckGPUHealth verifies that the GPUs are reachable via nvidia-smi.
func (d *GPUDetector) CheckGPUHealth() error {
	if err := exec.Command("nvidia-smi", "-L").Run(); err != nil {
		return fmt.Errorf("GPU health check failed: %w", err)
	}
	return nil
}
