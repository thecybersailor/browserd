package profile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Candidates are content-addressed. Publishing the current profile is the Host database's responsibility.
var operationName = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,128}$`)

// ValidateCandidatePrefix confines a Host-allocated operation to this profile.
func ValidateCandidatePrefix(source, prefix string) error {
	if _, err := parseS3ProfilePath(source); err != nil {
		return err
	}
	root := path.Dir(source)
	if i := strings.Index(root, "/versions/"); i >= 0 {
		root = root[:i]
	}
	if path.Clean(prefix) != prefix || path.Dir(prefix) != root+"/versions" || !operationName.MatchString(path.Base(prefix)) {
		return fmt.Errorf("candidatePrefix must be a Host-reserved operation under this profile's versions directory")
	}
	return nil
}

func CandidatePath(prefix string, data []byte) string {
	return fmt.Sprintf("%s/%x/profile.tgz", prefix, sha256.Sum256(data))
}

func validateImmutable(key string, data []byte) error {
	if _, err := parseS3ProfilePath(key); err != nil {
		return err
	}
	if key != CandidatePath(path.Dir(path.Dir(key)), data) {
		return fmt.Errorf("immutable profile path must match its SHA-256 content")
	}
	return nil
}

func (s *MemoryStore) PutImmutable(ctx context.Context, key string, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateImmutable(key, data); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.objects[key]; ok && !bytes.Equal(old.data, data) {
		return "", ErrVersionConflict
	}
	version := fileStoreVersion(data)
	s.objects[key] = memoryObject{data: append([]byte(nil), data...), version: version}
	s.lastPutPath = key
	return version, nil
}

func (s *FileStore) PutImmutable(ctx context.Context, key string, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateImmutable(key, data); err != nil {
		return "", err
	}
	version, err := s.Put(ctx, key, data, "new")
	if err == ErrVersionConflict {
		existing, v, found, getErr := s.Get(ctx, key)
		if getErr != nil {
			return "", getErr
		}
		if found && bytes.Equal(existing, data) {
			return v, nil
		}
	}
	return version, err
}
