//go:build integration && linux

package browser

import (
	"context"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Run against the real desktop stack in the browserd Linux image. The occupied
// display is the same condition observed in SESSION_INIT_FAILED during load testing.
func TestLiveRuntimeStartsWithOccupiedLegacyDisplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	occupied := exec.CommandContext(ctx, "Xvfb", ":613", "-screen", "0", "320x240x24", "-nolisten", "tcp")
	output := &tailBuffer{limit: 4096}
	occupied.Stdout = output
	occupied.Stderr = output
	if err := occupied.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var occupiedErr error
	go func() { occupiedErr = occupied.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = occupied.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			_ = occupied.Process.Kill()
			<-exited
		}
	})
	for {
		conn, err := net.DialTimeout("unix", "/tmp/.X11-unix/X613", 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case <-exited:
			t.Fatalf("occupied Xvfb exited: %v: %s", occupiedErr, output.String())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	const count = 4
	runtimes := make([]*LiveRuntime, count)
	results := make(chan error, count)
	for i := range runtimes {
		r, err := NewLiveRuntime(filepath.Join(t.TempDir(), "session"), 320, 240)
		if err != nil {
			t.Fatal(err)
		}
		// Force the previous allocator's collision output, independently of which
		// ephemeral TCP port the operating system happens to supply to this test.
		r.Plan.Display = ":613"
		runtimes[i] = r
		t.Cleanup(func() {
			if err := r.Stop(context.Background()); err != nil {
				t.Error(err)
			}
		})
		go func() { results <- r.Start(ctx) }()
	}
	for range count {
		if err := <-results; err != nil {
			t.Errorf("start alongside occupied display: %v", err)
		}
	}
	if t.Failed() {
		return
	}
	seen := map[string]bool{":613": true}
	for _, r := range runtimes {
		if r.Plan.Display == "" || seen[r.Plan.Display] {
			t.Errorf("display is missing or shared: %q", r.Plan.Display)
		}
		seen[r.Plan.Display] = true
		if got := strings.Join(r.ChromeEnv(), " "); got != "DISPLAY="+r.Plan.Display {
			t.Errorf("Chrome display: %s", got)
		}
		if err := r.Health(ctx); err != nil {
			t.Errorf("desktop health: %v", err)
		}
	}
	if err := occupied.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("unrelated occupied Xvfb was affected: %v", err)
	}
}
