package dockerbackend

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitHealthyCancellationStopsPolling(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		cancel()
	}))
	defer server.Close()
	runtime := &DockerRuntime{cfg: DockerRuntimeConfig{HealthTimeoutSeconds: 10}}
	if err := runtime.waitHealthy(ctx, server.URL); !errors.Is(err, context.Canceled) {
		t.Fatalf("health wait returned %v, want cancellation", err)
	}
}

func TestWaitHealthyDetectsReadinessWithoutOneSecondDelay(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	runtime := &DockerRuntime{cfg: DockerRuntimeConfig{HealthTimeoutSeconds: 10}}
	if err := runtime.waitHealthy(ctx, server.URL); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatalf("health requests = %d, want 2", requests.Load())
	}
}
