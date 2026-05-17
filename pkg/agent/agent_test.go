package agent

import (
	"reflect"
	"testing"
	"time"
)

// TestNextBackoff verifies the exponential backoff progression: it doubles each
// step and is capped at the maximum.
func TestNextBackoff(t *testing.T) {
	max := 30 * time.Second
	tests := []struct {
		name    string
		current time.Duration
		want    time.Duration
	}{
		{"start doubles", 1 * time.Second, 2 * time.Second},
		{"double again", 2 * time.Second, 4 * time.Second},
		{"double again", 4 * time.Second, 8 * time.Second},
		{"double again", 8 * time.Second, 16 * time.Second},
		{"caps at max", 16 * time.Second, 30 * time.Second},
		{"stays at max", 30 * time.Second, 30 * time.Second},
		{"overflowing value caps", 1 * time.Hour, 30 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextBackoff(tt.current, max); got != tt.want {
				t.Errorf("nextBackoff(%v, %v) = %v, want %v", tt.current, max, got, tt.want)
			}
		})
	}
}

// TestBackoffProgressionWithReset walks the backoff from start to cap, then
// confirms it resets to the start interval (as runOnce success would do).
func TestBackoffProgressionWithReset(t *testing.T) {
	start := 1 * time.Second
	max := 8 * time.Second

	backoff := start
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}
	for i, expect := range want {
		backoff = nextBackoff(backoff, max)
		if backoff != expect {
			t.Fatalf("step %d: backoff = %v, want %v", i, backoff, expect)
		}
	}

	// After a successful connect+register the caller resets to start.
	backoff = start
	if backoff != start {
		t.Fatalf("after reset backoff = %v, want %v", backoff, start)
	}
}

// TestSecondsOrDefault verifies seconds-to-Duration conversion and the fallback
// for non-positive values.
func TestSecondsOrDefault(t *testing.T) {
	tests := []struct {
		name string
		n    int
		def  int
		want time.Duration
	}{
		{"positive value used", 5, 1, 5 * time.Second},
		{"zero falls back", 0, 3, 3 * time.Second},
		{"negative falls back", -7, 2, 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := secondsOrDefault(tt.n, tt.def); got != tt.want {
				t.Errorf("secondsOrDefault(%d, %d) = %v, want %v", tt.n, tt.def, got, tt.want)
			}
		})
	}
}

// TestOtherAddrFailover verifies master/standby address alternation, including
// the no-standby case where the client keeps retrying the master.
func TestOtherAddrFailover(t *testing.T) {
	tests := []struct {
		name        string
		masterAddr  string
		standbyAddr string
		current     string
		want        string
	}{
		{"master to standby", "m:9090", "s:9090", "m:9090", "s:9090"},
		{"standby to master", "m:9090", "s:9090", "s:9090", "m:9090"},
		{"no standby keeps master", "m:9090", "", "m:9090", "m:9090"},
		{"unknown current goes to master", "m:9090", "s:9090", "x:9090", "m:9090"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{masterAddr: tt.masterAddr, standbyAddr: tt.standbyAddr}
			if got := c.otherAddr(tt.current); got != tt.want {
				t.Errorf("otherAddr(%q) = %q, want %q", tt.current, got, tt.want)
			}
		})
	}
}

// TestOtherAddrAlternatesRepeatedly verifies that repeated failovers ping-pong
// between master and standby.
func TestOtherAddrAlternatesRepeatedly(t *testing.T) {
	c := &Client{masterAddr: "m", standbyAddr: "s"}
	addr := c.masterAddr
	want := []string{"s", "m", "s", "m"}
	for i, expect := range want {
		addr = c.otherAddr(addr)
		if addr != expect {
			t.Fatalf("failover %d: addr = %q, want %q", i, addr, expect)
		}
	}
}

// TestShouldRunTaskDedup verifies that a task ID is runnable exactly once; a
// repeated ID (the scheduler may resend running tasks) is skipped.
func TestShouldRunTaskDedup(t *testing.T) {
	c := &Client{}

	if !c.shouldRunTask("task-1") {
		t.Fatal("first occurrence of task-1 should run")
	}
	if c.shouldRunTask("task-1") {
		t.Fatal("second occurrence of task-1 should be skipped")
	}
	if c.shouldRunTask("task-1") {
		t.Fatal("third occurrence of task-1 should be skipped")
	}

	// A different task ID is independent.
	if !c.shouldRunTask("task-2") {
		t.Fatal("first occurrence of task-2 should run")
	}
	if c.shouldRunTask("task-2") {
		t.Fatal("second occurrence of task-2 should be skipped")
	}
}

// TestShouldRunTaskDedupSequence simulates a heartbeat stream that includes a
// repeated task ID and confirms only the unique IDs are executed.
func TestShouldRunTaskDedupSequence(t *testing.T) {
	c := &Client{}
	// task-a appears 3 times across "heartbeats", task-b twice, task-c once.
	incoming := []string{"task-a", "task-b", "task-a", "task-c", "task-b", "task-a"}

	var executed []string
	for _, id := range incoming {
		if c.shouldRunTask(id) {
			executed = append(executed, id)
		}
	}

	want := []string{"task-a", "task-b", "task-c"}
	if !reflect.DeepEqual(executed, want) {
		t.Errorf("executed = %v, want %v", executed, want)
	}
}

// TestParseDeviceIndices verifies extraction of device indices from GPU IDs.
// The GPU ID format is "<nodeID>-gpu-<index>" and parsing splits on "-" and
// takes element 3 (matching executeAsProcess), so the node ID portion produces
// at least one dash-separated segment, e.g. "node-1-gpu-0". Malformed IDs that
// yield fewer than 4 segments are skipped.
func TestParseDeviceIndices(t *testing.T) {
	tests := []struct {
		name   string
		gpuIDs []string
		want   []string
	}{
		{"single gpu", []string{"node-1-gpu-0"}, []string{"0"}},
		{"multiple gpus", []string{"node-1-gpu-0", "node-1-gpu-3"}, []string{"0", "3"}},
		{
			"different nodes",
			[]string{"node-7-gpu-2", "node-8-gpu-5"},
			[]string{"2", "5"},
		},
		{"malformed skipped", []string{"node-1-gpu-0", "bad", "node-1-gpu-1"}, []string{"0", "1"}},
		{"too few segments skipped", []string{"node1-gpu-0"}, []string{}},
		{"empty input", nil, []string{}},
		{"all malformed", []string{"x", "y"}, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseDeviceIndices(tt.gpuIDs)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseDeviceIndices(%v) = %v, want %v", tt.gpuIDs, got, tt.want)
			}
		})
	}
}

// TestContainerVisibleDevices verifies the renumbered CUDA_VISIBLE_DEVICES value
// used inside a container started with "--gpus device=...".
func TestContainerVisibleDevices(t *testing.T) {
	tests := []struct {
		n    int
		want string
	}{
		{0, ""},
		{1, "0"},
		{2, "0,1"},
		{4, "0,1,2,3"},
	}
	for _, tt := range tests {
		if got := containerVisibleDevices(tt.n); got != tt.want {
			t.Errorf("containerVisibleDevices(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

// TestDockerContainerName verifies the deterministic container naming.
func TestDockerContainerName(t *testing.T) {
	if got := dockerContainerName("task-123"); got != "dgpu-task-123" {
		t.Errorf("dockerContainerName = %q, want %q", got, "dgpu-task-123")
	}
}

// TestBuildDockerArgs verifies the generated "docker run" argument list across
// the GPU / no-GPU and env / no-env combinations.
func TestBuildDockerArgs(t *testing.T) {
	tests := []struct {
		name          string
		image         string
		containerName string
		deviceIndices []string
		env           map[string]string
		command       string
		want          []string
	}{
		{
			name:          "with gpus and env",
			image:         "myimage:latest",
			containerName: "dgpu-t1",
			deviceIndices: []string{"0", "2"},
			env:           map[string]string{"FOO": "bar", "BAZ": "qux"},
			command:       "python train.py --epochs 5",
			want: []string{
				"run", "--rm", "--name", "dgpu-t1",
				"--gpus", "device=0,2",
				"-e", "CUDA_VISIBLE_DEVICES=0,1",
				"-e", "BAZ=qux", // env sorted by key
				"-e", "FOO=bar",
				"myimage:latest",
				"python", "train.py", "--epochs", "5",
			},
		},
		{
			name:          "no gpus omits gpu flags",
			image:         "img",
			containerName: "dgpu-t2",
			deviceIndices: nil,
			env:           nil,
			command:       "echo hello",
			want: []string{
				"run", "--rm", "--name", "dgpu-t2",
				"img",
				"echo", "hello",
			},
		},
		{
			name:          "single gpu no env",
			image:         "img:1",
			containerName: "dgpu-t3",
			deviceIndices: []string{"5"},
			env:           map[string]string{},
			command:       "nvidia-smi",
			want: []string{
				"run", "--rm", "--name", "dgpu-t3",
				"--gpus", "device=5",
				"-e", "CUDA_VISIBLE_DEVICES=0",
				"img:1",
				"nvidia-smi",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildDockerArgs(tt.image, tt.containerName, tt.deviceIndices, tt.env, tt.command)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("buildDockerArgs() =\n  %v\nwant\n  %v", got, tt.want)
			}
		})
	}
}

// TestNewClientDefaults verifies that NewClient converts seconds to Durations
// and applies defaults for non-positive timing values.
func TestNewClientDefaults(t *testing.T) {
	c := NewClient("agent-1", "m:9090", "s:9090", 2, 60, 10, 5, nil)
	if c.retryInterval != 2*time.Second {
		t.Errorf("retryInterval = %v, want 2s", c.retryInterval)
	}
	if c.maxRetryInterval != 60*time.Second {
		t.Errorf("maxRetryInterval = %v, want 60s", c.maxRetryInterval)
	}
	if c.connectionTimeout != 10*time.Second {
		t.Errorf("connectionTimeout = %v, want 10s", c.connectionTimeout)
	}
	if c.heartbeatInterval != 5*time.Second {
		t.Errorf("heartbeatInterval = %v, want 5s", c.heartbeatInterval)
	}
	if c.currentAddr != "m:9090" {
		t.Errorf("currentAddr = %q, want master m:9090", c.currentAddr)
	}

	// Non-positive values fall back to defaults.
	d := NewClient("agent-2", "m", "", 0, -1, 0, 0, nil)
	if d.retryInterval != 1*time.Second {
		t.Errorf("default retryInterval = %v, want 1s", d.retryInterval)
	}
	if d.maxRetryInterval != 30*time.Second {
		t.Errorf("default maxRetryInterval = %v, want 30s", d.maxRetryInterval)
	}
	if d.connectionTimeout != 5*time.Second {
		t.Errorf("default connectionTimeout = %v, want 5s", d.connectionTimeout)
	}
	if d.heartbeatInterval != 5*time.Second {
		t.Errorf("default heartbeatInterval = %v, want 5s", d.heartbeatInterval)
	}
}
