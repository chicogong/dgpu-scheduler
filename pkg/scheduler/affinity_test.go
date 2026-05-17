package scheduler

import (
	"fmt"
	"testing"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

// gpuPool builds an idle GPU pool from a node -> GPU-count spec.
func gpuPool(model string, nodes map[string]int) map[string]*models.GPU {
	pool := make(map[string]*models.GPU)
	for node, n := range nodes {
		for i := 0; i < n; i++ {
			g := &models.GPU{
				ID:          fmt.Sprintf("%s-gpu-%d", node, i),
				NodeID:      node,
				DeviceIndex: i,
				Model:       model,
				Status:      models.GPUStatusIdle,
			}
			pool[g.ID] = g
		}
	}
	return pool
}

// nodesOf returns the set of node IDs the GPUs belong to.
func nodesOf(gpus []*models.GPU) map[string]bool {
	s := make(map[string]bool)
	for _, g := range gpus {
		s[g.NodeID] = true
	}
	return s
}

func TestPickIdleGPUs_PrefersSingleNode(t *testing.T) {
	// node-a has 2 idle, node-b has 4. A 2-GPU request must land entirely on
	// one node; best-fit picks the smaller qualifying node (node-a).
	pool := gpuPool("V100", map[string]int{"node-a": 2, "node-b": 4})
	got := pickIdleGPUs(pool, nil, 2)
	if len(got) != 2 {
		t.Fatalf("got %d GPUs, want 2", len(got))
	}
	if ns := nodesOf(got); len(ns) != 1 || !ns["node-a"] {
		t.Errorf("2-GPU request spanned %v, want all on node-a", ns)
	}
}

func TestPickIdleGPUs_BestFitLeavesLargeBlocksFree(t *testing.T) {
	// A single-GPU request fills the smallest node, leaving the larger node
	// intact for future multi-GPU jobs.
	pool := gpuPool("V100", map[string]int{"small": 1, "big": 8})
	got := pickIdleGPUs(pool, nil, 1)
	if len(got) != 1 || got[0].NodeID != "small" {
		t.Errorf("1-GPU request landed on %+v, want node 'small'", got)
	}
}

func TestPickIdleGPUs_SpansNodesWhenNoneFits(t *testing.T) {
	// No single node has 4 idle GPUs; the request spans, using the fewest
	// nodes (the largest first).
	pool := gpuPool("V100", map[string]int{"node-a": 3, "node-b": 2, "node-c": 1})
	got := pickIdleGPUs(pool, nil, 4)
	if len(got) != 4 {
		t.Fatalf("got %d GPUs, want 4", len(got))
	}
	ns := nodesOf(got)
	if len(ns) != 2 {
		t.Errorf("4-GPU request used %d nodes, want 2 (fewest)", len(ns))
	}
	if !ns["node-a"] || !ns["node-b"] {
		t.Errorf("expected the two largest nodes a+b, got %v", ns)
	}
}

func TestPickIdleGPUs_SkipsBusyAndModelMismatch(t *testing.T) {
	pool := gpuPool("V100", map[string]int{"node-a": 2})
	pool["node-b-gpu-0"] = &models.GPU{ID: "node-b-gpu-0", NodeID: "node-b", Model: "A100", Status: models.GPUStatusIdle}
	pool["node-b-gpu-1"] = &models.GPU{ID: "node-b-gpu-1", NodeID: "node-b", Model: "V100", Status: models.GPUStatusBusy}

	a100 := "A100"
	if got := pickIdleGPUs(pool, &a100, 1); len(got) != 1 || got[0].Model != "A100" {
		t.Errorf("A100 request = %+v, want a single A100", got)
	}
	if got := pickIdleGPUs(pool, &a100, 2); got != nil {
		t.Error("only one idle A100 exists; a 2-GPU A100 request must return nil")
	}
}

func TestSchedulingColocatesMultiGPUTask(t *testing.T) {
	sm := newTestManager(t)
	addIdleGPUs(sm, "node-1", 4, "V100")
	addIdleGPUs(sm, "node-2", 4, "V100")
	setQuotaDirect(sm, 100, 100)
	eng := newActiveEngine(t, sm)

	sm.AddTask(pendingTask("multi", models.PriorityHigh, 3))
	eng.runSchedulingCycle()

	task, ok := sm.GetTask("multi")
	if !ok || len(task.AssignedGPUs) != 3 {
		t.Fatalf("task not scheduled with 3 GPUs: %+v", task)
	}
	nodeByID := make(map[string]string)
	for _, g := range sm.ListGPUs() {
		nodeByID[g.ID] = g.NodeID
	}
	want := nodeByID[task.AssignedGPUs[0]]
	for _, id := range task.AssignedGPUs {
		if nodeByID[id] != want {
			t.Errorf("multi-GPU task spans nodes: %s is on %s, want all on %s", id, nodeByID[id], want)
		}
	}
}
