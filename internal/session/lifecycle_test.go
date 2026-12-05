package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLifecycleLogsExplainTTLWithoutBrowserContent(t *testing.T) {
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	defer slog.SetDefault(previous)
	now := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC)
	m := NewManager(ManagerOptions{Workdir: t.TempDir(), Now: func() time.Time { return now }})
	fp := testFingerprintConfig()
	fp.Seed = "DO_NOT_LOG_FINGERPRINT"
	created, err := m.Create(CreateInput{ProfilePath: "/DO_NOT_LOG_PROFILE/profile.tgz", ProxyServer: "http://DO_NOT_LOG_PROXY:secret@example.invalid", TTLSeconds: 60, Fingerprint: fp})
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	if err := m.Touch(created.RuntimeSessionID, "navigate"); err != nil {
		t.Fatal(err)
	}
	if n := len(m.ClaimExpired(now.Add(61 * time.Second))); n != 1 {
		t.Fatalf("expired=%d", n)
	}
	if err := m.Delete(created.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	events := map[string]map[string]any{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry["runtime_session_id"] != created.RuntimeSessionID {
			t.Fatal("missing session identity")
		}
		events[entry["event"].(string)] = entry
	}
	for _, event := range []string{"created", "renewed", "expiry_claimed", "deleted"} {
		if events[event] == nil {
			t.Fatalf("missing %s", event)
		}
	}
	renewed := events["renewed"]
	if renewed["reason"] != "navigate" || renewed["ttl_sec"] != float64(60) || renewed["expires_at"] != now.Add(time.Minute).Format(time.RFC3339) {
		t.Fatalf("bad renewal=%v", renewed)
	}
	if strings.Contains(out.String(), "DO_NOT_LOG") || strings.Contains(out.String(), "secret") {
		t.Fatal("lifecycle log exposed profile, fingerprint or proxy content")
	}
}

func TestFailedProfileCleanupRetainsQuarantinedSession(t *testing.T) {
	m := NewManager(ManagerOptions{Workdir: t.TempDir()}).(*manager)
	var id, dir string
	err := m.WithExclusiveProfile(CreateInput{ProfilePath: "/test/profile.tgz", Fingerprint: testFingerprintConfig()}, func(sessionID string) error {
		id = sessionID
		info, e := m.Get(id)
		if e != nil {
			t.Fatal(e)
		}
		dir = filepath.Dir(info.ProfileDir)
		return ErrCleanupIncomplete
	})
	if !errors.Is(err, ErrCleanupIncomplete) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("unconfirmed cleanup deleted profile")
	}
	if _, err := m.Get(id); !errors.Is(err, ErrSessionNotFound) {
		t.Fatal("failed session reusable")
	}
	if len(m.ClaimExpired(time.Now().Add(time.Hour))) != 0 {
		t.Fatal("quarantined cleanup was silently retried")
	}
	if err := m.Delete(id); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupFailureDoesNotResurrectDeletedSession(t *testing.T) {
	m := NewManager(ManagerOptions{Workdir: t.TempDir()}).(*manager)
	err := m.WithExclusiveProfile(CreateInput{ProfilePath: "/test/profile.tgz", Fingerprint: testFingerprintConfig()}, func(id string) error {
		if err := m.Delete(id); err != nil {
			t.Fatal(err)
		}
		return ErrCleanupIncomplete
	})
	if !errors.Is(err, ErrCleanupIncomplete) {
		t.Fatalf("got %v", err)
	}
	if len(m.sessions) != 0 {
		t.Fatal("deleted session was recreated during error handling")
	}
}

func TestMarkClosingRetainsProfileAndRejectsRenewalUntilDelete(t *testing.T) {
	m := NewManager(ManagerOptions{Workdir: t.TempDir()})
	input := CreateInput{ProfilePath: "/closing/profile.tgz", Fingerprint: testFingerprintConfig()}
	out, err := m.Create(input)
	if err != nil {
		t.Fatal(err)
	}
	info, err := m.Get(out.RuntimeSessionID)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := m.MarkClosing(out.RuntimeSessionID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.Get(out.RuntimeSessionID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Get: %v", err)
	}
	if err := m.Touch(out.RuntimeSessionID, "serve_live_view"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("Touch: %v", err)
	}
	if _, err := os.Stat(info.ProfileDir); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(input); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("closing profile lost ownership: %v", err)
	}
	if err := m.Delete(out.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkClosing(out.RuntimeSessionID); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("deleted session recreated: %v", err)
	}
	if _, err := m.Create(input); err != nil {
		t.Fatalf("deleted profile not released: %v", err)
	}
}
