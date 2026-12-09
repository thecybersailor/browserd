package browser

import (
	browserrt "browserd/internal/runtime"
	"context"
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestCloseDropsSnapshot(t *testing.T) {
	for _, active := range []bool{false, true} {
		state := browserrt.NewState()
		state.ReplaceSnapshot("done", browserrt.SnapshotState{SnapshotID: "s", Page: browserrt.PageState{Tree: make([]byte, 1<<20)}})
		s := &Service{state: state, browsers: map[string]*activeBrowser{}}
		if active {
			s.browsers["done"] = &activeBrowser{}
		}
		if err := s.Close("done"); err != nil {
			t.Fatal(err)
		}
		if _, err := state.GetSnapshot("done"); !errors.Is(err, browserrt.ErrSnapshotNotFound) {
			t.Fatalf("snapshot retained: %v", err)
		}
	}
}
func TestCloseStopsChromeDescendantsAfterLeaderExit(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30 & wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	b := &activeBrowser{cmd: cmd}
	s := &Service{browsers: map[string]*activeBrowser{"chrome": b}}
	if err := s.Close("chrome"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-cmd.Process.Pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("group survived close: %v", err)
	}
}
func TestQueuedStartupCancelsWithoutStartingChrome(t *testing.T) {
	s := NewService(nil, nil, nil)
	s.startupSlots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	b := &activeBrowser{rootCtx: ctx}
	result := make(chan error, 1)
	go func() { result <- s.startBrowser("queued", b) }()
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued startup ignored cancellation")
	}
	if b.cmd != nil {
		t.Fatal("cancelled queue launched Chrome")
	}
}
func TestResidentAdmissionRejectsBeforeStarting(t *testing.T) {
	s := NewService(nil, nil, nil)
	s.maxBrowsers = 1
	s.browsers["active"] = &activeBrowser{}
	if _, err := s.ensureBrowser("extra"); !errors.Is(err, ErrBrowserCapacity) {
		t.Fatal(err)
	}
	if len(s.browsers) != 1 {
		t.Fatal("capacity rejection leaked reservation")
	}
}

func TestResidentCapacityAccountsForThreads(t *testing.T) {
	for _, tc := range []struct {
		memory, pids string
		want         int
	}{{"4294967296", "512", 4}, {"4294967296", "1024", 5}, {"2147483648", "512", 2}, {"max", "max", 16}, {"17179869184", "max", 16}, {"max", "1024", 8}} {
		if got := browserCapacityForLimits(tc.memory, tc.pids); got != tc.want {
			t.Fatalf("memory=%s pids=%s got=%d want=%d", tc.memory, tc.pids, got, tc.want)
		}
	}
}
