package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// repoRoot returns the repository root relative to this test file.
func repoRoot(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not determine test file location")
	}
	// pkg/config/config_extra_test.go → ../../
	return filepath.Join(filepath.Dir(filename), "..", "..")
}

// TestLoadSchedulerConfig_DefaultYAML verifies that configs/scheduler.yaml
// (which uses online_percent=0.7, batch_percent=0.3) loads without error.
func TestLoadSchedulerConfig_DefaultYAML(t *testing.T) {
	path := filepath.Join(repoRoot(t), "configs", "scheduler.yaml")
	cfg, err := LoadSchedulerConfig(path)
	if err != nil {
		t.Fatalf("default scheduler.yaml should load successfully, got: %v", err)
	}
	if cfg.Scheduler.Role != "master" {
		t.Errorf("expected role master, got %q", cfg.Scheduler.Role)
	}
}

// TestLoadAgentConfig_DefaultYAML verifies that configs/agent.yaml loads
// without error and that the agent ID is auto-populated from the hostname.
func TestLoadAgentConfig_DefaultYAML(t *testing.T) {
	path := filepath.Join(repoRoot(t), "configs", "agent.yaml")
	cfg, err := LoadAgentConfig(path)
	if err != nil {
		t.Fatalf("default agent.yaml should load successfully, got: %v", err)
	}
	if cfg.Agent.ID == "" {
		t.Error("agent.id should be auto-populated from hostname when empty in config")
	}
}

// TestValidateSchedulerConfig_Extra covers additional validation paths.
func TestValidateSchedulerConfig_Extra(t *testing.T) {
	base := func() *SchedulerConfig {
		cfg := &SchedulerConfig{}
		cfg.Server.GRPCAddress = ":9090"
		cfg.Server.HTTPAddress = ":8080"
		cfg.Scheduler.Role = "master"
		cfg.Quota.OnlinePercent = 0.7
		cfg.Quota.BatchPercent = 0.3
		return cfg
	}

	tests := []struct {
		name      string
		mutate    func(*SchedulerConfig)
		wantErr   bool
		errSubstr string
	}{
		{
			name:    "valid standby role",
			mutate:  func(c *SchedulerConfig) { c.Scheduler.Role = "standby" },
			wantErr: false,
		},
		{
			name:      "invalid role",
			mutate:    func(c *SchedulerConfig) { c.Scheduler.Role = "worker" },
			wantErr:   true,
			errSubstr: "scheduler.role",
		},
		{
			name:      "missing grpc address",
			mutate:    func(c *SchedulerConfig) { c.Server.GRPCAddress = "" },
			wantErr:   true,
			errSubstr: "grpc_address",
		},
		{
			name:      "missing http address",
			mutate:    func(c *SchedulerConfig) { c.Server.HTTPAddress = "" },
			wantErr:   true,
			errSubstr: "http_address",
		},
		{
			name:      "quota sum not 1.0",
			mutate:    func(c *SchedulerConfig) { c.Quota.BatchPercent = 0.4 },
			wantErr:   true,
			errSubstr: "quota",
		},
		{
			name: "quota sum exactly 1.0 via float arithmetic",
			mutate: func(c *SchedulerConfig) {
				// 0.1+0.9 may not be exact in IEEE 754; must still pass.
				c.Quota.OnlinePercent = 0.1
				c.Quota.BatchPercent = 0.9
			},
			wantErr: false,
		},
		{
			name:      "negative schedule_interval",
			mutate:    func(c *SchedulerConfig) { c.Scheduler.ScheduleInterval = -1 },
			wantErr:   true,
			errSubstr: "schedule_interval",
		},
		{
			name:      "negative snapshot_interval",
			mutate:    func(c *SchedulerConfig) { c.Scheduler.SnapshotInterval = -5 },
			wantErr:   true,
			errSubstr: "snapshot_interval",
		},
		{
			name:      "negative replication heartbeat_interval",
			mutate:    func(c *SchedulerConfig) { c.Replication.HeartbeatInterval = -2 },
			wantErr:   true,
			errSubstr: "heartbeat_interval",
		},
		{
			name:      "negative replication heartbeat_timeout",
			mutate:    func(c *SchedulerConfig) { c.Replication.HeartbeatTimeout = -6 },
			wantErr:   true,
			errSubstr: "heartbeat_timeout",
		},
		{
			name:      "negative agent heartbeat_timeout",
			mutate:    func(c *SchedulerConfig) { c.Agent.HeartbeatTimeout = -1 },
			wantErr:   true,
			errSubstr: "heartbeat_timeout",
		},
		{
			name:    "zero intervals are allowed",
			mutate:  func(c *SchedulerConfig) { c.Scheduler.ScheduleInterval = 0 },
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mutate(cfg)
			err := validateSchedulerConfig(cfg)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.errSubstr)
				} else if tt.errSubstr != "" && !strings.Contains(err.Error(), tt.errSubstr) {
					t.Errorf("expected error to contain %q, got: %v", tt.errSubstr, err)
				}
			} else {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
			}
		})
	}
}

// TestValidateAgentConfig_Extra covers additional agent validation paths.
func TestValidateAgentConfig_Extra(t *testing.T) {
	base := func() *AgentConfig {
		cfg := &AgentConfig{}
		cfg.Agent.ID = "agent-1"
		cfg.Scheduler.MasterAddress = "scheduler:9090"
		cfg.GPU.DetectionMethod = "nvml"
		cfg.Executor.ExecutionMethod = "process"
		return cfg
	}

	tests := []struct {
		name      string
		mutate    func(*AgentConfig)
		wantErr   bool
		errSubstr string
	}{
		{
			name:    "valid nvml + docker",
			mutate:  func(c *AgentConfig) { c.Executor.ExecutionMethod = "docker" },
			wantErr: false,
		},
		{
			name:    "valid nvidia-smi + process",
			mutate:  func(c *AgentConfig) { c.GPU.DetectionMethod = "nvidia-smi" },
			wantErr: false,
		},
		{
			name:      "invalid detection method",
			mutate:    func(c *AgentConfig) { c.GPU.DetectionMethod = "manual" },
			wantErr:   true,
			errSubstr: "detection_method",
		},
		{
			name:      "invalid execution method",
			mutate:    func(c *AgentConfig) { c.Executor.ExecutionMethod = "kubernetes" },
			wantErr:   true,
			errSubstr: "execution_method",
		},
		{
			name:      "missing master address",
			mutate:    func(c *AgentConfig) { c.Scheduler.MasterAddress = "" },
			wantErr:   true,
			errSubstr: "master_address",
		},
		{
			name:      "negative heartbeat_interval",
			mutate:    func(c *AgentConfig) { c.Agent.HeartbeatInterval = -1 },
			wantErr:   true,
			errSubstr: "heartbeat_interval",
		},
		{
			name:      "negative health_check_interval",
			mutate:    func(c *AgentConfig) { c.GPU.HealthCheckInterval = -30 },
			wantErr:   true,
			errSubstr: "health_check_interval",
		},
		{
			name:      "negative connection_timeout",
			mutate:    func(c *AgentConfig) { c.Scheduler.ConnectionTimeout = -1 },
			wantErr:   true,
			errSubstr: "connection_timeout",
		},
		{
			name:      "negative retry_interval",
			mutate:    func(c *AgentConfig) { c.Scheduler.RetryInterval = -2 },
			wantErr:   true,
			errSubstr: "retry_interval",
		},
		{
			name:      "negative max_retry_interval",
			mutate:    func(c *AgentConfig) { c.Scheduler.MaxRetryInterval = -30 },
			wantErr:   true,
			errSubstr: "max_retry_interval",
		},
		{
			name:    "zero intervals are allowed",
			mutate:  func(c *AgentConfig) { c.Agent.HeartbeatInterval = 0 },
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mutate(cfg)
			err := validateAgentConfig(cfg)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.errSubstr)
				} else if tt.errSubstr != "" && !strings.Contains(err.Error(), tt.errSubstr) {
					t.Errorf("expected error to contain %q, got: %v", tt.errSubstr, err)
				}
			} else {
				if err != nil {
					t.Errorf("expected no error, got: %v", err)
				}
			}
		})
	}
}

// TestAgentIDAutoDefault verifies that an empty agent.id is replaced by
// the system hostname when loading via LoadAgentConfig.
func TestAgentIDAutoDefault(t *testing.T) {
	content := `
agent:
  id: ""
  heartbeat_interval: 5
scheduler:
  master_address: "scheduler:9090"
gpu:
  detection_method: "nvml"
executor:
  execution_method: "process"
`
	tmp, err := os.CreateTemp("", "agent-autoid-*.yaml")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		t.Fatalf("failed to write temp file: %v", err)
	}
	tmp.Close()

	cfg, err := LoadAgentConfig(tmp.Name())
	if err != nil {
		t.Fatalf("LoadAgentConfig failed: %v", err)
	}

	hostname, _ := os.Hostname()
	if cfg.Agent.ID != hostname {
		t.Errorf("expected agent ID %q (hostname), got %q", hostname, cfg.Agent.ID)
	}
}
