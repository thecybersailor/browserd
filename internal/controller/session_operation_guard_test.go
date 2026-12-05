package controller

import "testing"

func TestSessionOperationGuard(t *testing.T) {
	var g sessionOperationGuard
	release, ok := g.tryAcquire("one", "test")
	if !ok {
		t.Fatal("first denied")
	}
	if _, ok = g.tryAcquire("one", "test"); ok {
		t.Fatal("concurrent request admitted")
	}
	other, ok := g.tryAcquire("two", "test")
	if !ok {
		t.Fatal("different session blocked")
	}
	other()
	release()
	release()
	if len(g.busy) != 0 {
		t.Fatal("leaked entries")
	}
	release, ok = g.tryAcquire("one", "test")
	if !ok {
		t.Fatal("released session blocked")
	}
	release()
}

func TestQuarantineAllowsOnlyDeletionAndOldReleaseCannotUnlockIt(t *testing.T) {
	var g sessionOperationGuard
	oldRelease, _ := g.tryAcquire("one", "navigate")
	g.quarantine("one")
	if _, ok := g.tryAcquire("one", "snapshot"); ok {
		t.Fatal("quarantined session admitted a normal operation")
	}
	release, ok := g.tryAcquire("one", "delete_session")
	if !ok {
		t.Fatal("explicit cleanup recovery blocked")
	}
	oldRelease()
	if _, ok := g.tryAcquire("one", "delete_session"); ok {
		t.Fatal("old owner released ongoing cleanup")
	}
	g.quarantine("one")
	release()
	if _, ok := g.tryAcquire("one", "navigate"); ok {
		t.Fatal("failed deletion lost quarantine")
	}
	release, ok = g.tryAcquire("one", "delete_session")
	if !ok {
		t.Fatal("second cleanup recovery blocked")
	}
	release()
	if len(g.busy) != 0 {
		t.Fatal("successful deletion left an operation reservation")
	}
}
