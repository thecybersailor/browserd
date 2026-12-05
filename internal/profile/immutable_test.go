package profile

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestOSSImmutableWritesNeedNoConditionalHeaders(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("If-Match") != "" || r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(400)
			fmt.Fprint(w, "<Error><Code>NotImplemented</Code></Error>")
			return
		}
		switch r.Method {
		case "PUT":
			data, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = data
			w.Header().Set("ETag", "\"opaque-oss-etag\"")
		case "GET":
			data, ok := objects[r.URL.Path]
			if !ok {
				w.WriteHeader(404)
				return
			}
			w.Write(data)
		default:
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	s, err := NewS3Store(S3StoreConfig{Endpoint: server.URL, Region: "us-east-1", Bucket: "private", AccessKeyID: "test", SecretAccessKey: "test", ForcePathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	prefix := "/test/versions/1234567890abcdef"
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data := []byte("archive")
			if _, err := s.PutImmutable(context.Background(), CandidatePath(prefix, data), data); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	data, version, found, err := s.Get(context.Background(), CandidatePath(prefix, []byte("archive")))
	if err != nil || !found || string(data) != "archive" || version != fileStoreVersion(data) {
		t.Fatalf("read: %s %s %t %v", data, version, found, err)
	}
	if _, err := s.PutImmutable(context.Background(), CandidatePath(prefix, data), []byte("different")); err == nil {
		t.Fatal("allowed overwrite with different content")
	}
	if len(objects) != 1 {
		t.Fatalf("objects: %d", len(objects))
	}
}

func TestImmutableStoresPreserveOldContent(t *testing.T) {
	file, err := NewFileStore(FileStoreConfig{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []interface {
		Store
		localCASStore
	}{NewMemoryStore(), file} {
		original := []byte("old")
		if _, err := store.Put(context.Background(), "/test/profile.tgz", original, "new"); err != nil {
			t.Fatal(err)
		}
		for _, body := range [][]byte{[]byte("one"), []byte("two"), []byte("one")} {
			key := CandidatePath("/test/versions/1234567890abcdef", body)
			if _, err := store.PutImmutable(context.Background(), key, body); err != nil {
				t.Fatal(err)
			}
		}
		got, _, _, err := store.Get(context.Background(), "/test/profile.tgz")
		if err != nil || string(got) != "old" {
			t.Fatalf("original changed: %s %v", got, err)
		}
	}
}
