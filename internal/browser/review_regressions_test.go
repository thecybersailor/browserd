package browser

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"browserd/internal/session"
)

// The process exits only after Close's complete worker budget expires. A later
// explicit Close must be able to confirm that exit instead of caching timeout forever.
func TestReviewCloseCanConfirmLateExit(t *testing.T) {
	cmd := cleanupTestProcess(t)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	observed := make(chan struct{})
	b := &activeBrowser{live: &LiveRuntime{processes: []*liveProcess{{name: "late-exit", cmd: cmd, done: observed}}}}
	s := &Service{browsers: map[string]*activeBrowser{"late": b}}
	if err := s.Close("late"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first Close: %v", err)
	}
	select {
	case <-b.close.done:
	case <-time.After(time.Second):
		t.Fatal("worker stuck")
	}
	<-exited
	close(observed) // all child exits are now confirmed
	if err := s.Close("late"); err != nil {
		t.Fatalf("all children have exited, but repeated Close still fails: %v", err)
	}
}

// A helper's leader can terminate while a same-group child ignores SIGTERM.
// Reporting successful Stop requires terminating that child as well.
func TestReviewStopConfirmsWholeProcessGroup(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "child.pid")
	ready := filepath.Join(dir, "child.ready")
	r := &LiveRuntime{runtimeSessionID: "review-group"}
	proc, err := r.startProcess(context.Background(), LiveCommand{Name: "/bin/sh", Args: []string{"-c", `trap 'exit 0' TERM; (trap '' TERM; echo ready > "$2"; exec sleep 30) >/dev/null 2>&1 & echo $! > "$1"; wait`, "review", marker, ready}})
	if err != nil {
		t.Fatal(err)
	}
	r.processes = []*liveProcess{proc}
	defer func() { _ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGKILL); <-proc.done }()
	var child int
	for until := time.Now().Add(time.Second); time.Now().Before(until); {
		raw, _ := os.ReadFile(marker)
		child, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		if _, err := os.Stat(ready); child > 0 && err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if child == 0 {
		t.Fatal("child not started")
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatal("child did not install signal handler")
	}
	if err := r.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(child, 0); err == nil {
		t.Fatalf("Stop returned success with %d tracked processes but descendant PID %d is still alive", len(r.processes), child)
	}
}

type reviewPausedManager struct {
	session.Manager
	entered chan struct{}
	resume  chan struct{}
}

func (m *reviewPausedManager) Get(id string) (session.SessionInfo, error) {
	info, err := m.Manager.Get(id)
	close(m.entered)
	<-m.resume
	return info, err
}

// Reaper/live-view concurrency can close a session while ensureBrowser has read
// its metadata but has not registered its activeBrowser yet.
func TestReviewClosePreventsInFlightStartup(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "launched")
	bin := filepath.Join(dir, "fake-chrome")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho launched > \"$REVIEW_CHROME_MARKER\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROME_BIN", bin)
	t.Setenv("REVIEW_CHROME_MARKER", marker)
	t.Setenv("BROWSERD_LIVE_ENABLED", "false")
	mgr := session.NewManager(session.ManagerOptions{Workdir: dir})
	out, err := mgr.Create(session.CreateInput{ProfilePath: "/review/profile.tgz", Fingerprint: FingerprintFromSeed("review")})
	if err != nil {
		t.Fatal(err)
	}
	paused := &reviewPausedManager{Manager: mgr, entered: make(chan struct{}), resume: make(chan struct{})}
	s := NewService(paused, nil, nil)
	finished := make(chan error, 1)
	go func() { finished <- s.PrepareSession(out.RuntimeSessionID) }()
	<-paused.entered
	closed := make(chan error, 1)
	go func() { closed <- s.Close(out.RuntimeSessionID) }()
	// A close must not report success while initialization still owns resources.
	select {
	case err := <-closed:
		t.Fatalf("Close returned before startup handed off: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(paused.resume)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := mgr.Delete(out.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(8 * time.Second):
		t.Fatal("startup stuck")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("Chrome launched after Close succeeded and session/profile had been deleted")
	}
}

func TestCloseCancelsPartialChromeStartupAndWaitsForExit(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "pid")
	bin := filepath.Join(dir, "fake-chrome")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho $$ > \"$REVIEW_CHROME_MARKER\"\nexec sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROME_BIN", bin)
	t.Setenv("REVIEW_CHROME_MARKER", marker)
	t.Setenv("BROWSERD_LIVE_ENABLED", "false")
	mgr := session.NewManager(session.ManagerOptions{Workdir: dir})
	out, err := mgr.Create(session.CreateInput{ProfilePath: "/review/profile.tgz", Fingerprint: FingerprintFromSeed("review")})
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(mgr, nil, nil)
	finished := make(chan error, 1)
	go func() { finished <- s.PrepareSession(out.RuntimeSessionID) }()
	var pid int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ := os.ReadFile(marker)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if pid == 0 {
		t.Fatal("test Chrome did not start")
	}
	if err := s.Close(out.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("cancelled startup reported success")
		}
	case <-time.After(time.Second):
		t.Fatal("startup did not observe cancellation")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Chrome not reaped: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.browsers) != 0 {
		t.Fatal("partial startup retained after confirmed cleanup")
	}
}

func TestCheckpointWaitsForInitializingBrowser(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHROME_BIN", filepath.Join(dir, "missing-chrome"))
	mgr := session.NewManager(session.ManagerOptions{Workdir: dir})
	out, err := mgr.Create(session.CreateInput{ProfilePath: "/review/profile.tgz", Fingerprint: FingerprintFromSeed("review")})
	if err != nil {
		t.Fatal(err)
	}
	paused := &reviewPausedManager{Manager: mgr, entered: make(chan struct{}), resume: make(chan struct{})}
	s := NewService(paused, nil, nil)
	prepared := make(chan error, 1)
	go func() { prepared <- s.PrepareSession(out.RuntimeSessionID) }()
	<-paused.entered
	checkpoint := make(chan error, 1)
	go func() { checkpoint <- s.Checkpoint(out.RuntimeSessionID) }()
	select {
	case err := <-checkpoint:
		t.Fatalf("checkpoint returned before startup completed: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(paused.resume)
	if err := <-prepared; !errors.Is(err, ErrPlaywrightUnavailable) {
		t.Fatalf("prepare: %v", err)
	}
	if err := <-checkpoint; !errors.Is(err, ErrProfileCheckpointFailed) {
		t.Fatalf("checkpoint accepted failed startup: %v", err)
	}
}

// A successful leader exit can still leave its stdout pipe open in a child.
// Once the whole group is stopped, the old pipe-drain error must not quarantine
// a session forever.
func TestStopRecoversAfterInheritedOutputPipeTimeout(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	r := &LiveRuntime{runtimeSessionID: "pipe-timeout"}
	proc, err := r.startProcess(context.Background(), LiveCommand{Name: "/bin/sh", Args: []string{"-c", `(trap '' TERM; echo ready > "$1"; exec sleep 30) & while [ ! -f "$1" ]; do sleep 0.01; done; exit 0`, "review", ready}})
	if err != nil {
		t.Fatal(err)
	}
	r.processes = []*liveProcess{proc}
	defer func() { _ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGKILL); <-proc.done }()
	select {
	case <-proc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("leader Wait did not finish")
	}
	if !errors.Is(proc.err, exec.ErrWaitDelay) {
		t.Fatalf("expected inherited-pipe timeout: %v", proc.err)
	}
	if err := r.Stop(context.Background()); err != nil {
		t.Fatalf("could not confirm cleanup after pipe timeout: %v", err)
	}
	if err := syscall.Kill(-proc.cmd.Process.Pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("group survived: %v", err)
	}
}
