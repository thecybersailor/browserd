package profile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func exerciseCAS(t *testing.T, a, b Store) {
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
func TestS3UsesConditionalWritesAndResponseETag(t *testing.T) {
	var mu sync.Mutex
	body := []byte(nil)
	version := ""
	seq := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "PUT":
			if r.Header.Get("If-None-Match") != "*" && r.Header.Get("If-Match") == "" {
				t.Error("unconditional PUT")
				w.WriteHeader(500)
				return
			}
			if (r.Header.Get("If-None-Match") == "*" && version != "") || (r.Header.Get("If-Match") != "" && r.Header.Get("If-Match") != "\""+version+"\"") {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(412)
				fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
				return
			}
			body, _ = io.ReadAll(r.Body)
			seq++
			version = fmt.Sprintf("v%d", seq)
			w.Header().Set("ETag", "\""+version+"\"")
		case "GET":
			w.Header().Set("ETag", "\""+version+"\"")
			w.Write(body)
		default:
			t.Errorf("unexpected request %s; version must come from the same object response", r.Method)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	cfg := S3StoreConfig{Endpoint: server.URL, Region: "us-east-1", Bucket: "private", AccessKeyID: "test", SecretAccessKey: "test", ForcePathStyle: true}
	a, err := NewS3Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewS3Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	exerciseCAS(t, a, b)
	data, ver, found, err := a.Get(context.Background(), "/concurrent/profile.tgz")
	if err != nil || !found || len(data) == 0 || ver != "v2" {
		t.Fatalf("read body/version: %q %q %t %v", data, ver, found, err)
	}
}
