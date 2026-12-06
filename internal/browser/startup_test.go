package browser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"browserd/internal/profile"
	"browserd/internal/session"
)

func TestChromeStartupBeyondFiveSeconds(t *testing.T) {
	binary := os.Getenv("CHROME_BIN")
	if binary == "" {
		t.Skip("set CHROME_BIN for real slow-start validation")
	}
	dir := t.TempDir()
	launcher := filepath.Join(dir, "slow-chrome")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nsleep 6\nexec "+quote(binary)+" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHROME_BIN", launcher)
	t.Setenv("BROWSERD_LIVE_ENABLED", "false")
	manager := session.NewManager(session.ManagerOptions{Store: profile.NewMemoryStore(), Workdir: dir})
	created, err := manager.Create(session.CreateInput{ProfilePath: "/slow-start/profile.tgz", Fingerprint: FingerprintFromSeed("slow-start")})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(manager, nil, nil)
	t.Cleanup(func() { _ = svc.Close(created.RuntimeSessionID) })
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	if err := svc.PrepareSessionContext(ctx, created.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Evaluate(ctx, created.RuntimeSessionID, EvaluateInput{Script: "return 42"}); err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	pid := svc.browsers[created.RuntimeSessionID].cmd.Process.Pid
	svc.mu.Unlock()
	if err := svc.Close(created.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Chrome process group survived close: %v", err)
	}
}

func TestChromeStartupFailureReclaimsResources(t *testing.T) {
	for _, tc := range []struct {
		name, script     string
		cancelAfterStart bool
		want             error
		max              time.Duration
	}{
		{"process_exit", "exit 7", false, nil, 2 * time.Second},
		{"request_cancel", "sleep 60 &\nwait", true, context.Canceled, 8 * time.Second},
		{"startup_timeout", "sleep 60 &\nwait", false, context.DeadlineExceeded, 25 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			launcher := filepath.Join(dir, "chrome")
			marker := filepath.Join(dir, "pid")
			if err := os.WriteFile(launcher, []byte("#!/bin/sh\necho $$ > \"$STARTUP_TEST_PID\"\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CHROME_BIN", launcher)
			t.Setenv("STARTUP_TEST_PID", marker)
			t.Setenv("BROWSERD_LIVE_ENABLED", "false")
			manager := session.NewManager(session.ManagerOptions{Store: profile.NewMemoryStore(), Workdir: dir})
			created, err := manager.Create(session.CreateInput{ProfilePath: "/failed-start/profile.tgz", Fingerprint: FingerprintFromSeed("failed-start")})
			if err != nil {
				t.Fatal(err)
			}
			svc := NewService(manager, nil, nil)
			t.Cleanup(func() { _ = svc.Close(created.RuntimeSessionID) })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			start := time.Now()
			finished := make(chan error, 1)
			go func() { finished <- svc.PrepareSessionContext(ctx, created.RuntimeSessionID) }()
			if tc.cancelAfterStart {
				deadline := time.Now().Add(5 * time.Second)
				for {
					if _, statErr := os.Stat(marker); statErr == nil {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("test Chrome did not start")
					}
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
			}
			select {
			case err = <-finished:
			case <-time.After(tc.max):
				t.Fatal("startup did not finish within its test budget")
			}
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("startup error = %v, want %v", err, tc.want)
			}
			if time.Since(start) > tc.max {
				t.Fatalf("startup failure took %s; should finish within %s", time.Since(start), tc.max)
			}
			if tc.name == "process_exit" && !strings.Contains(err.Error(), "exit status 7") {
				t.Fatalf("lost process exit cause: %v", err)
			}
			startupErr := err
			raw, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("failed startup leaked process group: %v", err)
			}
			svc.mu.Lock()
			remaining := len(svc.browsers)
			svc.mu.Unlock()
			if remaining != 0 || len(svc.startupSlots) != 0 {
				t.Fatalf("failed startup retained browser capacity or startup slot: %v", startupErr)
			}
		})
	}
}

func TestWaitForDevToolsStopsOnDeadlineCancellationOrExit(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		_, err := waitForDevToolsWS(context.Background(), t.TempDir(), 20*time.Millisecond, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want deadline exceeded, got %v", err)
		}
	})
	for _, tc := range []string{"cancelled", "exited"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			// A leftover port file must not override a known cancellation or process exit.
			if err := os.WriteFile(filepath.Join(dir, "DevToolsActivePort"), []byte("12345\n/devtools/browser/old\n"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			want := errChromeExitedBeforeDevTools
			if tc == "cancelled" {
				cancel()
				want = context.Canceled
			} else {
				close(done)
			}
			_, err := waitForDevToolsWS(ctx, dir, time.Second, done)
			if !errors.Is(err, want) {
				t.Fatalf("want %v, got %v", want, err)
			}
		})
	}
}
