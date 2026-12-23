//go:build integration && linux

package controller_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"browserd/internal/browser"
	"browserd/internal/controller"
	"browserd/internal/profile"
	"browserd/internal/session"
)

// Run in a browserd container with private IPC and tini as PID 1. Process
// group exit alone cannot detect detached SysV shared memory segments.
func TestLiveSessionSysVShmCleanup(t *testing.T) {
	t.Setenv("BROWSERD_LIVE_ENABLED", "true")
	segments := func(t *testing.T) int {
		t.Helper()
		raw, err := os.ReadFile("/proc/sysvipc/shm")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(strings.TrimSpace(string(raw)), "\n") // exclude header
	}
	newController := func(t *testing.T) *controller.SessionController {
		before := segments(t)
		t.Cleanup(func() {
			if after := segments(t); after != before {
				t.Errorf("SysV segments before session: %d, after cleanup: %d", before, after)
			}
		})
		m := session.NewManager(session.ManagerOptions{Store: profile.NewMemoryStore(), Workdir: t.TempDir()})
		return controller.NewSessionController(m, browser.NewService(m, nil, nil), "")
	}

	t.Run("delete", func(t *testing.T) {
		h := newController(t)
		id := createTestSession(t, h)
		w := httptest.NewRecorder()
		h.DeleteSession(w, httptest.NewRequest(http.MethodDelete, "/", nil), id)
		if w.Code != http.StatusOK {
			t.Fatalf("delete: %d %s", w.Code, w.Body)
		}
	})

	t.Run("startup_failure", func(t *testing.T) {
		h := newController(t)
		// Fail after x11vnc is ready, before Chrome publishes DevTools.
		t.Setenv("CHROME_BIN", "/bin/false")
		body, err := json.Marshal(map[string]any{
			"profilePath": "/test/profile.tgz",
			"fingerprint": browser.FingerprintFromSeed("shm"),
		})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.CreateSession(w, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body)))
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "Chrome exited before DevTools") {
			t.Fatalf("expected Chrome startup failure: %d %s", w.Code, w.Body)
		}
	})

	t.Run("expiry", func(t *testing.T) {
		h := newController(t)
		createTestSession(t, h)
		if n := h.ReapExpiredSessions(time.Now().Add(time.Hour)); n != 1 {
			t.Fatalf("reaped %d sessions, want 1", n)
		}
	})
}
