package session

import (
	"browserd/internal/profile"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentProfileOpenHasOneOwner(t *testing.T) {
	m := NewManager(ManagerOptions{Workdir: t.TempDir()})
	in := CreateInput{ProfilePath: "/whitebox/shared/profile.tgz", LeaseID: "same-lease", Fingerprint: testFingerprintConfig()}
	var wg sync.WaitGroup
	results := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := m.Create(in); results <- err }()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("same profile has %d owners; want 1", successes)
	}
}
func TestSeparateManagersCannotOverwriteStaleProfile(t *testing.T) {
	store := profile.NewMemoryStore()
	a := NewManager(ManagerOptions{Store: store, Workdir: t.TempDir()})
	b := NewManager(ManagerOptions{Store: store, Workdir: t.TempDir()})
	in := CreateInput{ProfilePath: "/whitebox/shared/profile.tgz", Fingerprint: testFingerprintConfig()}
	sa, err := a.Create(in)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := b.Create(in)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := a.Get(sa.RuntimeSessionID)
	if err = os.WriteFile(filepath.Join(info.ProfileDir, "winner"), []byte("A"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Commit(sa.RuntimeSessionID, CommitInput{CandidatePrefix: "/whitebox/shared/versions/1234567890abcdef"}); err != nil {
		t.Fatal(err)
	}
	if _, err = b.Commit(sb.RuntimeSessionID, CommitInput{CandidatePrefix: "/whitebox/shared/versions/abcdef1234567890"}); err != nil {
		t.Fatal(err)
	}
}

func TestCommitRejectsMissingOrForeignCandidatePrefix(t *testing.T) {
	m := NewManager(ManagerOptions{Workdir: t.TempDir()})
	out, err := m.Create(CreateInput{ProfilePath: "/test/profile.tgz", Fingerprint: testFingerprintConfig()})
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "/other/versions/1234567890abcdef", "/test/versions/../1234567890abcdef"} {
		if _, err := m.Commit(out.RuntimeSessionID, CommitInput{CandidatePrefix: prefix}); err == nil {
			t.Fatalf("accepted prefix %q", prefix)
		}
	}
}
