package profile

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
)

type localCASStore interface {
	Put(context.Context, string, []byte, string) (string, error)
}

func exerciseCAS(t *testing.T, a, b localCASStore) {
	t.Helper()
	ctx := context.Background()
	key := "/concurrent/profile.tgz"
	version, err := a.Put(ctx, key, []byte("initial"), "new")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			st := a
			if i%2 != 0 {
				st = b
			}
			_, err := st.Put(ctx, key, []byte(fmt.Sprint(i)), version)
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	ok := 0
	for err := range results {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrVersionConflict) {
			t.Fatal(err)
		}
	}
	if ok != 1 {
		t.Fatalf("writers succeeded=%d", ok)
	}
	if _, err := b.Put(ctx, key, []byte("stale-new"), "new"); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("create overwrote existing: %v", err)
	}
}
func TestMemoryCAS(t *testing.T) { s := NewMemoryStore(); exerciseCAS(t, s, s) }
func TestFileCASAcrossStoreInstances(t *testing.T) {
	root := t.TempDir()
	a, _ := NewFileStore(FileStoreConfig{Root: root})
	b, _ := NewFileStore(FileStoreConfig{Root: root})
	exerciseCAS(t, a, b)
}
