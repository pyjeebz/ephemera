package host

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pyjeebz/ephemera/internal/api"
)

// flaky is a backend whose Destroy fails the first failures times.
type flaky struct {
	mu       sync.Mutex
	failures int
	destroys int
	live     map[string]bool
}

func (b *flaky) Create(_ context.Context, id string, _ api.Spec) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.live == nil {
		b.live = map[string]bool{}
	}
	b.live[id] = true
	return nil
}

func (b *flaky) CopyIn(context.Context, string, io.Reader) error { return nil }

func (b *flaky) Exec(context.Context, string, api.ExecRequest, io.Writer, io.Writer) (int, error) {
	return 0, nil
}

func (b *flaky) Dial(context.Context, string, int) (net.Conn, error) {
	return nil, errors.New("no ports here")
}

func (b *flaky) Destroy(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.destroys++
	if b.failures > 0 {
		b.failures--
		return errors.New("destroy failed")
	}
	delete(b.live, id)
	return nil
}

func (b *flaky) state(id string) (alive bool, destroys int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.live[id], b.destroys
}

// expiring makes a host whose sandboxes live for life, with short retry
// waits, and creates sandbox "sb" on it.
func expiring(t *testing.T, be *flaky, life time.Duration, key ed25519.PrivateKey) *Server {
	t.Helper()
	s := &Server{Backend: be, Key: key, MaxLifetime: life, BackendName: "test",
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		retryWaits: &[2]time.Duration{5 * time.Millisecond, 20 * time.Millisecond}}
	if err := s.Create(context.Background(), api.HostCreateRequest{ID: "sb", TokenHash: "hash", Spec: api.Spec{Image: "image"}}); err != nil {
		t.Fatal(err)
	}
	return s
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// waitFor polls cond for up to five seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func (s *Server) finalRecord(id string) *api.SignedRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.sandboxes[id]; e != nil {
		return e.final
	}
	return nil
}

// A destroy at the maximum lifetime that fails is tried again, so the
// sandbox still ends, expired, with a record for the CLI to collect.
func TestExpireRetriesAFailedDestroy(t *testing.T) {
	be := &flaky{failures: 3}
	s := expiring(t, be, 20*time.Millisecond, newKey(t))
	waitFor(t, "the sandbox outlived its lifetime", func() bool { alive, _ := be.state("sb"); return !alive })
	if _, n := be.state("sb"); n != 4 {
		t.Errorf("Destroy ran %d times, want 4: three failures and the one that worked", n)
	}
	waitFor(t, "no signed record waits for the CLI", func() bool { return s.finalRecord("sb") != nil })
	var rec api.Record
	if err := json.Unmarshal(s.finalRecord("sb").Record, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Ended != "expired" || !rec.DiskDeleted {
		t.Errorf("record: ended %q, disk deleted %v; want expired, true", rec.Ended, rec.DiskDeleted)
	}
}

// While the destroy keeps failing, the sandbox stays in the host's table,
// so its heartbeats keep reporting it as running, which it is.
func TestExpireKeepsTheSandboxWhileItRuns(t *testing.T) {
	be := &flaky{failures: 1 << 30}
	s := expiring(t, be, 10*time.Millisecond, newKey(t))
	waitFor(t, "the destroy was not tried again", func() bool { _, n := be.state("sb"); return n >= 3 })
	if !s.has("sb") {
		t.Error("a sandbox that is still running left the host's table")
	}
	if s.finalRecord("sb") != nil {
		t.Error("a sandbox that is still running has a final record")
	}
	// Once the backend recovers, the next try ends it.
	be.mu.Lock()
	be.failures = 0
	be.mu.Unlock()
	waitFor(t, "the sandbox outlived its lifetime", func() bool { return s.finalRecord("sb") != nil })
}

// A sandbox destroyed without a signed record isn't destroyed again and
// again: another try can't sign it either.
func TestExpireDoesNotRetryAnUnsignedRecord(t *testing.T) {
	be := &flaky{}
	expiring(t, be, 10*time.Millisecond, nil)
	waitFor(t, "the sandbox outlived its lifetime", func() bool { alive, _ := be.state("sb"); return !alive })
	time.Sleep(100 * time.Millisecond) // several retry waits
	if _, n := be.state("sb"); n != 1 {
		t.Errorf("Destroy ran %d times, want 1", n)
	}
}
