package session

import (
	"context"
	"errors"
	"testing"

	"browserd/internal/profile"
)

func TestCancelledCandidateUploadCanRetryWithoutChangingLoadedIdentity(t *testing.T) {
	store := profile.NewMemoryStore()
	mgr := NewManager(ManagerOptions{Store: store, Workdir: t.TempDir()})
	out, err := mgr.Create(CreateInput{ProfilePath: "/test/profile.tgz", Fingerprint: testFingerprintConfig()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	in := CommitInput{Context: ctx, CandidatePrefix: "/test/versions/1234567890abcdef"}
	if _, err := mgr.Commit(out.RuntimeSessionID, in); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	info, err := mgr.Get(out.RuntimeSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Saving || info.ProfilePath != "/test/profile.tgz" || info.Version != out.ResolvedVersion {
		t.Fatalf("changed loaded identity: %+v", info)
	}
	in.Context = context.Background()
	saved, err := mgr.Commit(out.RuntimeSessionID, in)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ProfilePath == info.ProfilePath {
		t.Fatal("overwrote source")
	}
	if _, _, found, _ := store.Get(context.Background(), info.ProfilePath); found {
		t.Fatal("published before Host CAS")
	}
	if err := mgr.MarkClosing(out.RuntimeSessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Commit(out.RuntimeSessionID, in); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("closing session accepted save: %v", err)
	}
}
