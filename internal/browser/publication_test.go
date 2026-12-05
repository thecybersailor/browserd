package browser

import (
	"errors"
	"testing"

	"browserd/internal/session"
)

func TestSavingSessionCannotRestartBrowser(t *testing.T) {
	mgr := session.NewManager(session.ManagerOptions{Workdir: t.TempDir()})
	out, err := mgr.Create(session.CreateInput{ProfilePath: "/saving/profile.tgz", Fingerprint: FingerprintFromSeed("saving")})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.BeginSave(out.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	service := NewService(mgr, nil, nil)
	if err := service.PrepareSession(out.RuntimeSessionID); !errors.Is(err, ErrSessionClosing) {
		t.Fatalf("save restarted browser: %v", err)
	}
	if err := service.Checkpoint(out.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Delete(out.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
}
