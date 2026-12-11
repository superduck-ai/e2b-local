//go:build darwin && cgo

package applecontainer

import (
	"context"
	"errors"
	"testing"
	"time"

	gateway "e2b-local/internal/gateway"
)

func TestAppleContainerSameSandboxCreationWaitCanBeCancelled(t *testing.T) {
	first := newTestAppleRuntime(writeTestAppleEnvdBinary(t), &fakeAppleClient{image: testImageDescription()})
	second := newTestAppleRuntime(first.cfg.EnvdBinary, &fakeAppleClient{image: testImageDescription()})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	entered := make(chan struct{})
	release := make(chan struct{})
	first.checkHealthy = func(ctx context.Context, _ string) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	done := make(chan error, 1)
	go func() {
		_, err := first.CreateSandbox(ctx, gateway.SandboxRuntimeCreateRequest{SandboxID: t.Name(), TemplateID: "ubuntu-2404"})
		done <- err
	}()
	t.Cleanup(func() {
		close(release)
		if err := <-done; err != nil {
			t.Errorf("first creation: %v", err)
		}
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first creation did not reach health check")
	}
	secondCtx, secondCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer secondCancel()
	second.checkHealthy = func(context.Context, string) error { return nil }
	_, err := second.CreateSandbox(secondCtx, gateway.SandboxRuntimeCreateRequest{SandboxID: t.Name(), TemplateID: "ubuntu-2404"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected expired lock wait, got %v", err)
	}
}

func TestAppleContainerDifferentSandboxCreationsOverlap(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)
	entered := make(chan string, 2)
	release := make(chan struct{})
	done := make(chan error, 2)
	envdPath := writeTestAppleEnvdBinary(t)
	for _, id := range []string{t.Name() + "-first", t.Name() + "-second"} {
		runtime := newTestAppleRuntime(envdPath, &fakeAppleClient{image: testImageDescription()})
		runtime.checkHealthy = func(ctx context.Context, _ string) error {
			entered <- id
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		go func() {
			_, err := runtime.CreateSandbox(ctx, gateway.SandboxRuntimeCreateRequest{SandboxID: id, TemplateID: "ubuntu-2404"})
			done <- err
		}()
	}
	t.Cleanup(func() {
		close(release)
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("creation: %v", err)
			}
		}
	})
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("different sandbox creations are serialized")
		}
	}
}
