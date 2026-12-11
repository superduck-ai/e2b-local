package dockerbackend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

func newImageInspectTestRuntime(t *testing.T, handler http.HandlerFunc) *DockerRuntime {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithHTTPClient(server.Client()), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return &DockerRuntime{client: cli}
}

func TestDigestImageInspectConcurrentAndWarm(t *testing.T) {
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := newImageInspectTestRuntime(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return
			}
		}
		if !strings.HasPrefix(req.URL.Path, "/v1.47/images/") || !strings.HasSuffix(req.URL.Path, "/json") {
			t.Errorf("unexpected request %s", req.URL.Path)
		}
		json.NewEncoder(w).Encode(dockertypes.ImageInspect{ID: "test-image-id"})
	})
	var workers sync.WaitGroup
	lookup := func(ref string) {
		got, img, err := r.resolveSandboxImage(ctx, ref)
		if err != nil || got.name != ref || img.ID != "test-image-id" {
			t.Errorf("lookup %s: ref=%q ID=%q err=%v", ref, got, img.ID, err)
		}
	}
	workers.Go(func() { lookup("repo/a@" + digest) })
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for i := 0; i < 11; i++ {
		workers.Go(func() { lookup("repo/b@" + digest) })
	}
	// Another digest can complete while the first one is still in flight.
	lookup("repo/a@" + other)
	close(release)
	workers.Wait()
	for _, ref := range []string{"repo/a@" + digest, digest, "repo/b@" + other} {
		lookup(ref)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("two distinct digests made %d inspect requests", got)
	}
}

func TestImageInspectRetriesMissingDigest(t *testing.T) {
	const pinned = "repo/base@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var calls atomic.Int32
	r := newImageInspectTestRuntime(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]string{"message": "image missing"})
			return
		}
		json.NewEncoder(w).Encode(dockertypes.ImageInspect{ID: "image-1"})
	})
	if _, _, err := r.resolveSandboxImage(t.Context(), pinned); err == nil {
		t.Fatal("missing digest resolved")
	}
	for range 2 {
		_, img, err := r.resolveSandboxImage(t.Context(), pinned)
		if err != nil || img.ID != "image-1" {
			t.Fatalf("ID=%q err=%v", img.ID, err)
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("got %d inspections, want 2", got)
	}
}

func TestDigestImageInspectCancellation(t *testing.T) {
	const ref = "repo/base@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	leader, stopLeader := context.WithCancel(ctx)
	defer stopLeader()
	entered := make(chan struct{})
	var calls atomic.Int32
	r := newImageInspectTestRuntime(t, func(w http.ResponseWriter, req *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
			<-req.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(dockertypes.ImageInspect{ID: "retried"})
	})
	leaderErr := make(chan error, 1)
	go func() {
		_, _, err := r.resolveSandboxImage(leader, ref)
		leaderErr <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waiter, stopWaiter := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stopWaiter()
	if _, _, err := r.resolveSandboxImage(waiter, ref); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting caller returned %v", err)
	}
	result := make(chan string, 1)
	go func() {
		_, img, _ := r.resolveSandboxImage(ctx, ref)
		result <- img.ID
	}()
	stopLeader()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("first inspection returned %v", err)
	}
	if got := <-result; got != "retried" || calls.Load() != 2 {
		t.Fatalf("healthy caller got image %q after %d inspections", got, calls.Load())
	}
}

func TestDockerStartupPinsTagsBeforeFirstSandbox(t *testing.T) {
	const tag = "team/base:latest"
	const first = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const second = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var moved atomic.Bool
	var lists, inspections atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.47")
		case strings.HasSuffix(req.URL.Path, "/images/json"):
			lists.Add(1)
			id := first
			tags := []string{tag, "team/other:v1"}
			if moved.Load() {
				id = second
				tags = append(tags, "team/new:v2")
			}
			json.NewEncoder(w).Encode([]image.Summary{{ID: id, RepoTags: tags}})
		case strings.HasSuffix(req.URL.Path, "/images/"+first+"/json"):
			inspections.Add(1)
			json.NewEncoder(w).Encode(dockertypes.ImageInspect{ID: first})
		case strings.HasSuffix(req.URL.Path, "/images/"+second+"/json"):
			inspections.Add(1)
			json.NewEncoder(w).Encode(dockertypes.ImageInspect{ID: second})
		default:
			t.Errorf("unexpected Docker request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	start := func() *DockerRuntime {
		r, err := NewDockerRuntime(DockerRuntimeConfig{Host: server.URL}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.client.Close() })
		return r
	}
	check := func(r *DockerRuntime, name, want string) {
		t.Helper()
		pin, img, err := r.resolveSandboxImage(t.Context(), name)
		if err != nil || pin.createRef != want || img.ID != want {
			t.Fatalf("lookup %s: pin=%+v inspect=%q err=%v", name, pin, img.ID, err)
		}
	}
	r := start()
	moved.Store(true)
	for _, name := range []string{tag, "docker.io/team/base:latest", "base", "base:latest", "team/other:v1"} {
		check(r, name, first)
	}
	if lists.Load() != 1 || inspections.Load() != 1 {
		t.Fatalf("startup pins used %d lists, %d inspections", lists.Load(), inspections.Load())
	}
	check(r, "team/new:v2", second)
	check(r, tag, first)
	check(r, "new:v2", second)
	if lists.Load() != 2 || inspections.Load() != 2 {
		t.Fatalf("post-start discovery used %d lists, %d inspections", lists.Load(), inspections.Load())
	}
	check(start(), tag, second)
}
