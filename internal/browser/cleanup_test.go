package browser

import (
	"context"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"
)

func cleanupTestProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd
}

func TestLiveStopDeadlineKillsAllGroupsWithoutWaitingForever(t *testing.T) {
	a, b := cleanupTestProcess(t), cleanupTestProcess(t)
	// Simulate a Wait that cannot return (kernel I/O or inherited output pipe).
	// The real children are still waited exactly once by the test.
	exited := make(chan error, 2)
	go func() { exited <- a.Wait() }()
	go func() { exited <- b.Wait() }()
	live := &LiveRuntime{processes: []*liveProcess{
		{name: "first", cmd: a, done: make(chan struct{})},
		{name: "second", cmd: b, done: make(chan struct{})},
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := live.Stop(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("Stop ignored deadline")
	}
	for i := 0; i < 2; i++ {
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Fatal("remaining process group not killed")
		}
	}
	if len(live.processes) != 2 {
		t.Fatal("unconfirmed exits were forgotten")
	}
}

func TestCloseWaitIsBoundedAndDoesNotBlockAnotherSession(t *testing.T) {
	cmd := cleanupTestProcess(t)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	blocked := make(chan struct{})
	b := &activeBrowser{live: &LiveRuntime{processes: []*liveProcess{{name: "stalled", cmd: cmd, done: blocked}}}}
	s := &Service{browsers: map[string]*activeBrowser{"stalled": b, "healthy": {}}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.closeWithContext(ctx, "stalled"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want timeout, got %v", err)
	}
	if _, err := s.ensureBrowser("stalled"); !errors.Is(err, ErrSessionClosing) {
		t.Fatalf("stalled browser reusable: %v", err)
	}
	healthyCtx, healthyCancel := context.WithTimeout(context.Background(), time.Second)
	defer healthyCancel()
	if err := s.closeWithContext(healthyCtx, "healthy"); err != nil {
		t.Fatalf("other session blocked: %v", err)
	}
	// Finish the synthetic stalled Wait; no detached test goroutine is leaked.
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("desktop child did not exit")
	}
	close(blocked)
	select {
	case <-b.close.done:
	case <-time.After(time.Second):
		t.Fatal("cleanup did not finish after exit")
	}
	if b.close.err != nil {
		t.Fatal(b.close.err)
	}
}

func TestConcurrentCloseSharesOneProcessWait(t *testing.T) {
	b := &activeBrowser{cmd: cleanupTestProcess(t)}
	s := &Service{browsers: map[string]*activeBrowser{"one": b}}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- s.Close("one") }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("duplicate Wait or cleanup: %v", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.browsers) != 0 {
		t.Fatal("closed browser retained")
	}
}

func TestWaitChromeProcessExitDeadline(t *testing.T) {
	cmd := cleanupTestProcess(t)
	b := &activeBrowser{cmd: cmd}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := waitChromeProcessExit(ctx, b); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
	_ = cmd.Process.Kill()
	next, c := context.WithTimeout(context.Background(), time.Second)
	defer c()
	if err := waitChromeProcessExit(next, b); err != nil {
		t.Fatalf("wait was not shared: %v", err)
	}
}

func TestPublicCloseTimeoutRetainsFailureAndReleasesOtherSession(t *testing.T) {
	cmd := cleanupTestProcess(t)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	b := &activeBrowser{live: &LiveRuntime{processes: []*liveProcess{{name: "stalled-wait", cmd: cmd, done: make(chan struct{})}}}}
	s := &Service{browsers: map[string]*activeBrowser{"stalled": b, "healthy": {}}}
	start := time.Now()
	if err := s.Close("stalled"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline: %v", err)
	}
	if time.Since(start) > browserCloseTimeout+2*time.Second {
		t.Fatal("public Close exceeded budget")
	}
	select {
	case <-b.close.done:
	case <-time.After(time.Second):
		t.Fatal("cleanup worker itself did not finish")
	}
	if !errors.Is(b.close.err, context.DeadlineExceeded) {
		t.Fatalf("failure not preserved: %v", b.close.err)
	}
	if _, err := s.ensureBrowser("stalled"); !errors.Is(err, ErrSessionClosing) {
		t.Fatal("failed session became reusable")
	}
	if err := s.Close("healthy"); err != nil {
		t.Fatalf("other session blocked: %v", err)
	}
	s.mu.Lock()
	retained := s.browsers["stalled"] == b
	s.mu.Unlock()
	if !retained {
		t.Fatal("unconfirmed cleanup discarded browser")
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("test process left alive")
	}
}
