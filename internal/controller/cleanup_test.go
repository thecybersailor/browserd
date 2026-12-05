package controller_test

import (
	"browserd/internal/browser"
	"browserd/internal/controller"
	"browserd/internal/session"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type cleanupFailureBrowser struct{ fakeBrowserRuntime }

func (b *cleanupFailureBrowser) Close(id string) error {
	b.closeCalls = append(b.closeCalls, id)
	if id == "stalled" {
		return context.DeadlineExceeded
	}
	return nil
}
func TestReaperContinuesAfterCloseTimeoutWithoutDeletingFailedSession(t *testing.T) {
	m := &fakeSessionManager{claimExpired: []session.SessionInfo{{RuntimeSessionID: "stalled"}, {RuntimeSessionID: "healthy"}}}
	b := &cleanupFailureBrowser{}
	h := controller.NewSessionController(m, b, "")
	if n := h.ReapExpiredSessions(time.Now()); n != 1 {
		t.Fatalf("completed=%d", n)
	}
	if !reflect.DeepEqual(b.closeCalls, []string{"stalled", "healthy"}) {
		t.Fatalf("close calls=%v", b.closeCalls)
	}
	if !reflect.DeepEqual(m.deleteCalls, []string{"healthy"}) {
		t.Fatalf("failed session was deleted: %v", m.deleteCalls)
	}
}
func TestDeleteReportsCloseFailureAndRetainsSession(t *testing.T) {
	m := &fakeSessionManager{}
	h := controller.NewSessionController(m, &cleanupFailureBrowser{}, "")
	w := httptest.NewRecorder()
	h.DeleteSession(w, httptest.NewRequest("DELETE", "/", nil), "stalled")
	if w.Code != 503 || !strings.Contains(w.Body.String(), "SESSION_CLOSE_FAILED") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(m.deleteCalls) != 0 {
		t.Fatal("close failure was hidden")
	}
}

func TestFailedInitializationRetainsSessionIfCloseFails(t *testing.T) {
	m := &fakeSessionManager{createOut: session.CreateOutput{RuntimeSessionID: "stalled"}}
	b := &cleanupFailureBrowser{fakeBrowserRuntime: fakeBrowserRuntime{prepareErr: context.DeadlineExceeded}}
	h := controller.NewSessionController(m, b, "")
	// Existing helper uses the same complete fingerprint contract as production.
	body := `{"profilePath":"/test/profile.tgz","fingerprint":{"seed":"test","locale":"en-US","languages":["en-US"],"acceptLanguage":"en-US","timezone":"UTC","platform":"Linux x86_64","os":"Linux","userAgent":"test","viewportWidth":800,"viewportHeight":600,"screenWidth":800,"screenHeight":600,"deviceScaleFactor":1,"hardwareConcurrency":2,"deviceMemory":4,"webglVendor":"test","webglRenderer":"test"}}`
	w := httptest.NewRecorder()
	h.CreateSession(w, httptest.NewRequest("POST", "/", strings.NewReader(body)))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "SESSION_CLOSE_FAILED") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(m.deleteCalls) != 0 {
		t.Fatal("failed initialization cleanup deleted metadata")
	}
}

type lateCleanupBrowser struct {
	fakeBrowserRuntime
	ready atomic.Bool
}

func (b *lateCleanupBrowser) Navigate(ctx context.Context, _ string, _ browser.NavigateInput) (browser.NavigateOutput, error) {
	<-ctx.Done()
	return browser.NavigateOutput{}, ctx.Err()
}
func (b *lateCleanupBrowser) Close(_ string) error {
	if !b.ready.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

func TestDeleteCanRecoverFailedTaskStop(t *testing.T) {
	m := &fakeSessionManager{}
	b := &lateCleanupBrowser{}
	h := controller.NewSessionController(m, b, "")
	w := httptest.NewRecorder()
	h.Navigate(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"request_id":"late-cleanup","url":"about:blank","executionTimeoutMs":20}`)), "late")
	if w.Code != 202 {
		t.Fatalf("submit: %d %s", w.Code, w.Body)
	}
	id := decodeData(t, w)["browserd_task_id"].(string)
	w = httptest.NewRecorder()
	h.WatchTask(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"timeoutMs":1000}`)), id)
	if !strings.Contains(w.Body.String(), "TASK_STOP_FAILED") {
		t.Fatalf("watch: %s", w.Body)
	}
	w = httptest.NewRecorder()
	h.Snapshot(w, httptest.NewRequest("GET", "/", nil), "late")
	if w.Code != 409 {
		t.Fatalf("failed stop must remain isolated: %d", w.Code)
	}
	// An explicit deletion may recheck cleanup but must preserve isolation if
	// resources are still unconfirmed.
	w = httptest.NewRecorder()
	h.DeleteSession(w, httptest.NewRequest("DELETE", "/", nil), "late")
	if w.Code != 503 {
		t.Fatalf("cleanup recheck: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	h.Snapshot(w, httptest.NewRequest("GET", "/", nil), "late")
	if w.Code != 409 {
		t.Fatalf("failed recheck lost isolation: %d", w.Code)
	}
	b.ready.Store(true)
	w = httptest.NewRecorder()
	h.DeleteSession(w, httptest.NewRequest("DELETE", "/", nil), "late")
	if w.Code != 200 || !reflect.DeepEqual(m.deleteCalls, []string{"late"}) {
		t.Fatalf("recovery: %d %s deletes=%v", w.Code, w.Body, m.deleteCalls)
	}
}

type pendingPrepareBrowser struct {
	fakeBrowserRuntime
	entered chan struct{}
	resume  chan struct{}
}

func (b *pendingPrepareBrowser) PrepareSession(_ string) error {
	close(b.entered)
	<-b.resume
	return nil
}

func TestReaperDoesNotDeleteInitializingSession(t *testing.T) {
	m := session.NewManager(session.ManagerOptions{Workdir: t.TempDir()})
	b := &pendingPrepareBrowser{entered: make(chan struct{}), resume: make(chan struct{})}
	h := controller.NewSessionController(m, b, "")
	body := `{"profilePath":"/review/profile.tgz","ttlSec":1,"fingerprint":{"seed":"test","locale":"en-US","languages":["en-US"],"acceptLanguage":"en-US","timezone":"UTC","platform":"Linux x86_64","os":"Linux","userAgent":"test","viewportWidth":800,"viewportHeight":600,"screenWidth":800,"screenHeight":600,"deviceScaleFactor":1,"hardwareConcurrency":2,"deviceMemory":4,"webglVendor":"test","webglRenderer":"test"}}`
	finished := make(chan struct{})
	w := httptest.NewRecorder()
	go func() { h.CreateSession(w, httptest.NewRequest("POST", "/", strings.NewReader(body))); close(finished) }()
	<-b.entered
	if count := h.ReapExpiredSessions(time.Now().Add(time.Minute)); count != 0 {
		t.Fatal("reaped an initializing session")
	}
	close(b.resume)
	<-finished
	if w.Code != 200 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if count := h.ReapExpiredSessions(time.Now().Add(time.Minute)); count != 1 {
		t.Fatal("operation reservation was not released")
	}
}

type cleanupDeleteFailureManager struct {
	fakeSessionManager
	ready atomic.Bool
}

func (m *cleanupDeleteFailureManager) Delete(id string) error {
	if !m.ready.Load() {
		return errors.New("profile deletion not complete")
	}
	return m.fakeSessionManager.Delete(id)
}

func TestDeleteCanRecoverTaskProfileCleanupFailure(t *testing.T) {
	m := &cleanupDeleteFailureManager{}
	b := &lateCleanupBrowser{}
	b.ready.Store(true)
	h := controller.NewSessionController(m, b, "")
	w := httptest.NewRecorder()
	h.Navigate(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"request_id":"profile-cleanup","url":"about:blank","executionTimeoutMs":20}`)), "late")
	if w.Code != 202 {
		t.Fatalf("submit: %s", w.Body)
	}
	id := decodeData(t, w)["browserd_task_id"].(string)
	w = httptest.NewRecorder()
	h.WatchTask(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"timeoutMs":1000}`)), id)
	if !strings.Contains(w.Body.String(), "TASK_STOP_FAILED") {
		t.Fatalf("watch: %s", w.Body)
	}
	m.ready.Store(true)
	w = httptest.NewRecorder()
	h.DeleteSession(w, httptest.NewRequest("DELETE", "/", nil), "late")
	if w.Code != 200 {
		t.Fatalf("profile cleanup recovery blocked: %d %s", w.Code, w.Body)
	}
}

func (b *pendingPrepareBrowser) PrepareSessionContext(_ context.Context, id string) error {
	return b.PrepareSession(id)
}

func TestFailedDeleteClosesSessionMetadataUntilExplicitRecovery(t *testing.T) {
	m := session.NewManager(session.ManagerOptions{Workdir: t.TempDir()})
	created, err := m.Create(session.CreateInput{ProfilePath: "/review/profile.tgz", Fingerprint: browser.FingerprintFromSeed("close-state")})
	if err != nil {
		t.Fatal(err)
	}
	id := created.RuntimeSessionID
	info, err := m.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	b := &lateCleanupBrowser{}
	h := controller.NewSessionController(m, b, "")
	w := httptest.NewRecorder()
	h.DeleteSession(w, httptest.NewRequest("DELETE", "/", nil), id)
	if w.Code != 503 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if _, err := m.Get(id); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatal("failed deletion left metadata usable for browser recreation")
	}
	if err := m.Touch(id, "serve_live_view"); !errors.Is(err, session.ErrSessionNotFound) {
		t.Fatal("old live-view token can still renew a closing session")
	}
	if _, err := os.Stat(info.ProfileDir); err != nil {
		t.Fatal("unconfirmed cleanup deleted the profile", err)
	}
	b.ready.Store(true)
	w = httptest.NewRecorder()
	h.DeleteSession(w, httptest.NewRequest("DELETE", "/", nil), id)
	if w.Code != 200 {
		t.Fatalf("recovery: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(info.ProfileDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered profile still exists: %v", err)
	}
}
