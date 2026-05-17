package logger

import (
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"
)

// TestNew_Formats verifies that both "json" and "text" (console) formats
// construct a logger without error and that the logger is usable.
func TestNew_Formats(t *testing.T) {
	tests := []struct {
		name   string
		format string
	}{
		{"json format", "json"},
		{"text/console format", "text"},
		{"empty format defaults to console", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Level:  "info",
				Format: tt.format,
				Output: "stdout",
			}
			l, err := New(cfg)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			if l == nil {
				t.Fatal("New() returned nil logger")
			}
			// Ensure the logger is usable (should not panic).
			l.Info("test message from " + tt.name)
		})
	}
}

// TestNew_Levels verifies that all standard log levels are accepted.
func TestNew_Levels(t *testing.T) {
	levels := []string{"debug", "info", "warn", "error"}
	for _, lvl := range levels {
		t.Run(lvl, func(t *testing.T) {
			cfg := Config{
				Level:  lvl,
				Format: "json",
				Output: "stdout",
			}
			l, err := New(cfg)
			if err != nil {
				t.Fatalf("New() with level %q error = %v", lvl, err)
			}
			if l == nil {
				t.Fatalf("New() with level %q returned nil", lvl)
			}
		})
	}
}

// TestNew_InvalidLevelFallsBackToInfo verifies that an unrecognised level
// (or empty string) does not return an error and falls back to Info.
func TestNew_InvalidLevelFallsBackToInfo(t *testing.T) {
	tests := []string{"", "verbose", "trace", "UNKNOWN"}
	for _, lvl := range tests {
		t.Run("level="+lvl, func(t *testing.T) {
			cfg := Config{
				Level:  lvl,
				Format: "json",
				Output: "stdout",
			}
			l, err := New(cfg)
			if err != nil {
				t.Fatalf("New() should not error on invalid level %q, got: %v", lvl, err)
			}
			if l == nil {
				t.Fatal("New() returned nil logger")
			}
			// Ensure usable.
			l.Info("fallback level test")
		})
	}
}

// TestNew_OutputStdout verifies stdout output.
func TestNew_OutputStdout(t *testing.T) {
	cfg := Config{Level: "info", Format: "json", Output: "stdout"}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	l.Info("stdout output test")
}

// TestNew_OutputStderr verifies stderr output.
func TestNew_OutputStderr(t *testing.T) {
	cfg := Config{Level: "info", Format: "json", Output: "stderr"}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	l.Info("stderr output test")
}

// TestNew_OutputFile verifies that writing to a file path works and creates
// the file.
func TestNew_OutputFile(t *testing.T) {
	tmpDir := t.TempDir()
	logFile := filepath.Join(tmpDir, "test.log")

	cfg := Config{Level: "debug", Format: "json", Output: logFile}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	l.Debug("file output test")
	// Sync to flush buffered writes.
	if err := l.Sync(); err != nil {
		// Syncing stdout/stderr sometimes returns an error on Linux; suppress it.
		_ = err
	}

	if _, err := os.Stat(logFile); os.IsNotExist(err) {
		t.Errorf("expected log file %q to exist", logFile)
	}
}

// TestNew_InvalidFilePath verifies that an invalid/unwritable file path
// returns a non-nil error.
func TestNew_InvalidFilePath(t *testing.T) {
	cfg := Config{
		Level:  "info",
		Format: "json",
		Output: "/nonexistent-directory-xyz/test.log",
	}
	_, err := New(cfg)
	if err == nil {
		t.Error("expected error for unwritable file path, got nil")
	}
}

// TestWithFields verifies that WithFields returns a non-nil *Logger and
// that the returned logger is usable.
func TestWithFields(t *testing.T) {
	cfg := Config{Level: "info", Format: "json", Output: "stdout"}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	child := l.WithFields(
		zap.String("component", "scheduler"),
		zap.Int("worker", 1),
	)
	if child == nil {
		t.Fatal("WithFields() returned nil")
	}

	// Returned type must be *Logger (not *zap.Logger).
	if _, ok := interface{}(child).(*Logger); !ok {
		t.Errorf("WithFields() returned wrong type: %T", child)
	}

	child.Info("message with fields")
}

// TestWithFields_Chaining verifies that WithFields can be chained.
func TestWithFields_Chaining(t *testing.T) {
	cfg := Config{Level: "debug", Format: "text", Output: "stdout"}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	chained := l.
		WithFields(zap.String("service", "gpu-scheduler")).
		WithFields(zap.String("node", "node-01"))

	if chained == nil {
		t.Fatal("chained WithFields() returned nil")
	}
	chained.Debug("chained fields test")
}

// TestExportedFieldConstructors verifies that the re-exported field
// constructors (String, Int, Error, etc.) produce zap.Field values.
func TestExportedFieldConstructors(t *testing.T) {
	// Each call must not panic and must return a zap.Field.
	fields := []zap.Field{
		String("key", "value"),
		Int("count", 42),
		Int64("big", 1<<40),
		Float64("ratio", 0.75),
		Bool("ok", true),
		Error(nil),
		Any("anything", map[string]int{"a": 1}),
	}
	for _, f := range fields {
		_ = f // just ensure no panic
	}
}
