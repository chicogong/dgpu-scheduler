package api

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/chicogong/dgpu-scheduler/pkg/models"
)

// TestRESTServerLive starts the REST server on a real port and drives it with
// real HTTP requests through the full middleware stack (logging + CORS).
func TestRESTServerLive(t *testing.T) {
	s, sm, _ := newTestREST(t)
	sm.AddGPU(&models.GPU{ID: "g0", Model: "V100", Status: models.GPUStatusIdle})

	addr := freeAddr(t)
	if err := s.Start(addr); err != nil {
		t.Fatalf("REST Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})

	base := "http://" + addr
	client := &http.Client{Timeout: 3 * time.Second}

	if !waitUntil(5*time.Second, func() bool {
		resp, err := client.Get(base + "/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}) {
		t.Fatal("REST server did not become healthy")
	}

	// GET /api/v1/gpus through the logging + CORS middleware.
	resp, err := client.Get(base + "/api/v1/gpus")
	if err != nil {
		t.Fatalf("GET gpus: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET gpus: status %d body %s", resp.StatusCode, body)
	}

	// CORS preflight: OPTIONS must short-circuit with 200 and a CORS header.
	req, _ := http.NewRequest(http.MethodOptions, base+"/api/v1/tasks", nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("OPTIONS: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("OPTIONS status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Error("missing CORS Access-Control-Allow-Origin header")
	}
}
