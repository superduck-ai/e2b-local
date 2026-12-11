//go:build darwin && cgo

package applecontainer

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestXPCClientRejectsClosedAndMissingConnections(t *testing.T) {
	for name, client := range map[string]*XPCClient{
		"closed":  {closed: true},
		"missing": {},
	} {
		t.Run(name, func(t *testing.T) {
			err := client.useConnection(xpcAPIService, func(xpcBridgeConn) {
				t.Error("used an unavailable connection")
			})
			if err == nil || !strings.Contains(err.Error(), "closed") {
				t.Fatalf("expected closed connection error, got %v", err)
			}
		})
	}
}

func TestXPCClientConcurrentRequestsHoldConnectionsUntilComplete(t *testing.T) {
	conn, err := xpcConnect("com.e2b-local.test.concurrent")
	if err != nil {
		t.Fatal(err)
	}
	client := &XPCClient{apiConn: conn, kernelData: []byte("cached-kernel")}
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			done <- client.useConnection(xpcAPIService, func(xpcBridgeConn) {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
				}
			})
		}()
	}
	t.Cleanup(func() {
		close(release)
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("request: %v", err)
			}
		}
	})
	for range 2 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("connection requests were serialized")
		}
	}

	kernelRead := make(chan error, 1)
	go func() {
		data, err := client.defaultKernelData(ctx)
		if err == nil && string(data) != "cached-kernel" {
			err = fmt.Errorf("unexpected cached kernel: %q", data)
		}
		kernelRead <- err
	}()
	select {
	case err := <-kernelRead:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("cached kernel read blocked behind active XPC requests")
	}

	closed := make(chan struct{})
	go func() {
		client.Close()
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("closed connections before active requests completed")
	case <-time.After(50 * time.Millisecond):
	}
}
