package agent

import (
	"testing"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

func TestNewGPUDetector(t *testing.T) {
	d := NewGPUDetector("nvidia-smi", "node-1")
	if d.method != "nvidia-smi" || d.nodeID != "node-1" {
		t.Errorf("NewGPUDetector = %+v, want {nvidia-smi node-1}", d)
	}
}

func TestDetectGPUs_UnsupportedMethod(t *testing.T) {
	d := NewGPUDetector("manual", "node-1")
	if _, err := d.DetectGPUs(); err == nil {
		t.Error("unsupported detection method should return an error")
	}
}

func TestParseGPUInventory(t *testing.T) {
	// "index, name, memory.total" — comma-space, as nvidia-smi --format=csv emits.
	output := "0, Tesla V100-SXM2-32GB, 32768\n1, Tesla V100-SXM2-32GB, 32768"
	gpus, err := parseGPUInventory(output, "node-7")
	if err != nil {
		t.Fatalf("parseGPUInventory: %v", err)
	}
	if len(gpus) != 2 {
		t.Fatalf("got %d GPUs, want 2", len(gpus))
	}
	g := gpus[0]
	if g.ID != "node-7-gpu-0" || g.NodeID != "node-7" || g.DeviceIndex != 0 {
		t.Errorf("gpu[0] identity = %+v", g)
	}
	if g.Model != "Tesla V100-SXM2-32GB" {
		t.Errorf("gpu[0] model = %q", g.Model)
	}
	if g.Memory != 32768 {
		t.Errorf("gpu[0] memory = %d, want 32768", g.Memory)
	}
	if g.Status != models.GPUStatusIdle {
		t.Errorf("gpu[0] status = %q, want idle", g.Status)
	}
	if gpus[1].ID != "node-7-gpu-1" {
		t.Errorf("gpu[1] id = %q, want node-7-gpu-1", gpus[1].ID)
	}
}

func TestParseGPUInventory_MalformedAndEmpty(t *testing.T) {
	// Lines that are garbage or have non-numeric fields are skipped.
	output := "0, V100, 16384\ngarbage line\n2, A100, 40960\nx, bad, mem"
	gpus, err := parseGPUInventory(output, "n")
	if err != nil {
		t.Fatalf("parseGPUInventory: %v", err)
	}
	if len(gpus) != 2 {
		t.Errorf("got %d GPUs, want 2 (malformed lines skipped)", len(gpus))
	}

	if _, err := parseGPUInventory("", "n"); err == nil {
		t.Error("empty output should yield an error")
	}
	if _, err := parseGPUInventory("only,two", "n"); err == nil {
		t.Error("output with no valid GPU line should yield an error")
	}
}

func TestParseGPUStatuses(t *testing.T) {
	gpus := []models.GPU{
		{ID: "n-gpu-0", DeviceIndex: 0, Status: models.GPUStatusBusy},
		{ID: "n-gpu-1", DeviceIndex: 1, Status: models.GPUStatusIdle},
	}
	// "index, utilization, memory.used"
	statuses := parseGPUStatuses("0, 85, 12000\n1, 0, 100", gpus)
	if len(statuses) != 2 {
		t.Fatalf("got %d statuses, want 2", len(statuses))
	}
	if statuses[0].ID != "n-gpu-0" || statuses[0].Utilization != 85 || statuses[0].MemoryUsed != 12000 {
		t.Errorf("status[0] = %+v", statuses[0])
	}
	// The reported status carries the GPU's current allocation state.
	if statuses[0].Status != "busy" {
		t.Errorf("status[0].Status = %q, want busy", statuses[0].Status)
	}
	if statuses[1].ID != "n-gpu-1" || statuses[1].Utilization != 0 {
		t.Errorf("status[1] = %+v", statuses[1])
	}
}

func TestParseGPUStatuses_UnmatchedAndMalformed(t *testing.T) {
	gpus := []models.GPU{{ID: "n-gpu-0", DeviceIndex: 0, Status: models.GPUStatusIdle}}
	// index 5 matches no known GPU; "bad,line" and the non-numeric row are skipped.
	statuses := parseGPUStatuses("0, 50, 1000\n5, 99, 9999\nbad,line\n0, notanum, 1000", gpus)
	if len(statuses) != 1 {
		t.Fatalf("got %d statuses, want 1 (unmatched + malformed skipped)", len(statuses))
	}
	if statuses[0].ID != "n-gpu-0" {
		t.Errorf("status[0].ID = %q, want n-gpu-0", statuses[0].ID)
	}
	if got := parseGPUStatuses("", gpus); len(got) != 0 {
		t.Errorf("empty output yielded %d statuses, want 0", len(got))
	}
}

func TestGPUByIndex(t *testing.T) {
	gpus := []models.GPU{
		{ID: "a", DeviceIndex: 0},
		{ID: "b", DeviceIndex: 3},
	}
	if g, ok := gpuByIndex(gpus, 3); !ok || g.ID != "b" {
		t.Errorf("gpuByIndex(3) = %+v, %v, want b", g, ok)
	}
	if _, ok := gpuByIndex(gpus, 9); ok {
		t.Error("gpuByIndex(9) should report not found")
	}
}
