package controller_test

import (
	"browserd/internal/controller"
	"browserd/internal/session"
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

const regressionCreateBody = `{"profilePath":"/test/profile.tgz","fingerprint":{"seed":"test","locale":"en-US","languages":["en-US"],"acceptLanguage":"en-US","timezone":"UTC","platform":"Linux x86_64","os":"Linux","userAgent":"test","viewportWidth":800,"viewportHeight":600,"screenWidth":800,"screenHeight":600,"deviceScaleFactor":1,"hardwareConcurrency":2,"deviceMemory":4,"webglVendor":"test","webglRenderer":"test"}}`

type cancelledPrepare struct {
	fakeBrowserRuntime
	started chan struct{}
}

func (b *cancelledPrepare) PrepareSessionContext(ctx context.Context, _ string) error {
	close(b.started)
	<-ctx.Done()
	return ctx.Err()
}
func TestCancelledCreateCleansRuntimeAndProfile(t *testing.T) {
	b := &cancelledPrepare{started: make(chan struct{})}
	m := &fakeSessionManager{createOut: session.CreateOutput{RuntimeSessionID: "new"}}
	h := controller.NewSessionController(m, b, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r := httptest.NewRequest("POST", "/", strings.NewReader(regressionCreateBody)).WithContext(ctx)
	w := httptest.NewRecorder()
	go func() { h.CreateSession(w, r); close(done) }()
	<-b.started
	cancel()
	<-done
	if len(b.closeCalls) != 1 || len(m.deleteCalls) != 1 {
		t.Fatalf("cancel leaked runtime: close=%v delete=%v", b.closeCalls, m.deleteCalls)
	}
}
func TestDuplicateProfileReturnsConflict(t *testing.T) {
	m := &fakeSessionManager{createErr: session.ErrProfileInUse}
	h := controller.NewSessionController(m, &fakeBrowserRuntime{}, "")
	w := httptest.NewRecorder()
	h.CreateSession(w, httptest.NewRequest("POST", "/", strings.NewReader(regressionCreateBody)))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "PROFILE_IN_USE") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
