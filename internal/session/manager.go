package session

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"browserd/internal/fingerprint"
	"browserd/internal/profile"
)

var (
	ErrProfileInUse      = errors.New("profile is already in use")
	ErrCleanupIncomplete = errors.New("session cleanup incomplete")
	ErrInvalidRequest    = errors.New("invalid request")
	ErrSessionNotFound   = errors.New("session not found")
)

type CreateInput struct {
	ProfileTransfer bool
	ProfilePath     string
	LeaseID         string
	TTLSeconds      int
	Fingerprint     fingerprint.Config
	ProxyServer     string
}

type CreateOutput struct {
	RuntimeSessionID string `json:"runtimeSessionId"`
	CDPWsURL         string `json:"cdpWsUrl"`
	LeaseID          string `json:"leaseId"`
	ResolvedVersion  string `json:"resolvedVersion,omitempty"`
}

type CommitInput struct {
	Context         context.Context
	IfMatchVersion  string
	CandidatePrefix string
}

type CommitOutput struct {
	ProfilePath string `json:"profilePath"`
	NewVersion  string `json:"newVersion"`
	Bytes       int64  `json:"bytes"`
	DurationMs  int64  `json:"durationMs"`
}

type SessionInfo struct {
	Saving           bool
	ProfileTransfer  bool
	RuntimeSessionID string
	ProfilePath      string
	ProfileDir       string
	Version          string
	LeaseID          string
	TTLSeconds       int
	LastActiveAt     time.Time
	ExpiresAt        time.Time
	Fingerprint      fingerprint.Config
	ProxyServer      string
}

type runtimeSession struct {
	Saving           bool
	ProfileTransfer  bool
	RuntimeSessionID string
	ProfilePath      string
	ProfileDir       string
	Version          string
	LeaseID          string
	TTLSeconds       int
	LastActiveAt     time.Time
	ExpiresAt        time.Time
	Fingerprint      fingerprint.Config
	ProxyServer      string
	Closing          bool
}

type Manager interface {
	Create(input CreateInput) (CreateOutput, error)
	Commit(runtimeSessionID string, input CommitInput) (CommitOutput, error)
	BeginSave(runtimeSessionID string) error
	MarkClosing(runtimeSessionID string) error
	Delete(runtimeSessionID string) error
	Get(runtimeSessionID string) (SessionInfo, error)
	Touch(runtimeSessionID string, reason string) error
	ClaimExpired(now time.Time, excluded ...string) []SessionInfo
}

type ManagerOptions struct {
	Store      profile.Store
	Workdir    string
	CDPBaseURL string
	Now        func() time.Time
}

type manager struct {
	profileLocks map[string]*profileLock
	mu           sync.Mutex
	store        profile.Store
	workdir      string
	cdpBaseURL   string
	sessions     map[string]runtimeSession
	now          func() time.Time
}

func NewManager(opts ManagerOptions) Manager {
	workdir := strings.TrimSpace(opts.Workdir)
	if workdir == "" {
		workdir = filepath.Join(os.TempDir(), "browserd")
	}
	cdpBase := strings.TrimRight(strings.TrimSpace(opts.CDPBaseURL), "/")
	if cdpBase == "" {
		cdpBase = "ws://browserd:9222/devtools/browser"
	}
	st := opts.Store
	if st == nil {
		st = profile.NewMemoryStore()
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &manager{
		store:      st,
		workdir:    workdir,
		cdpBaseURL: cdpBase,
		sessions:   map[string]runtimeSession{},
		now:        now,
	}
}

func (m *manager) Create(input CreateInput) (CreateOutput, error) {
	canonical, err := normalizeProfilePath(input.ProfilePath)
	if err != nil {
		return CreateOutput{}, err
	}
	unlock := m.lockProfile(canonical)
	defer unlock()
	m.mu.Lock()
	for _, active := range m.sessions {
		if active.ProfilePath == canonical {
			m.mu.Unlock()
			return CreateOutput{}, fmt.Errorf("%w: runtimeSessionId=%s; close that session before opening this profile again", ErrProfileInUse, active.RuntimeSessionID)
		}
	}
	m.mu.Unlock()
	return m.create(input)
}

func (m *manager) create(input CreateInput) (out CreateOutput, retErr error) {
	profilePath, err := normalizeProfilePath(input.ProfilePath)
	if err != nil {
		return CreateOutput{}, ErrInvalidRequest
	}
	fp := input.Fingerprint.Normalized()
	if err := fp.Validate(); err != nil {
		return CreateOutput{}, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	ttl := normalizeTTLSeconds(input.TTLSeconds)
	leaseID := strings.TrimSpace(input.LeaseID)
	if leaseID == "" {
		leaseID = fmt.Sprintf("lease_%d", m.now().UnixNano())
	}
	rid := fmt.Sprintf("rt_%d_%d", m.now().UnixNano(), rand.Intn(1000))
	sessionRoot := filepath.Join(m.workdir, "sessions", rid)
	profileDir := filepath.Join(sessionRoot, "profile")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		return CreateOutput{}, err
	}

	defer func() {
		if retErr != nil {
			if err := os.RemoveAll(sessionRoot); err != nil {
				retErr = errors.Join(retErr, err)
			}
		}
	}()
	data, version, found, err := m.store.Get(context.Background(), profilePath)
	if err != nil {
		return CreateOutput{}, err
	}
	resolvedVersion := "new"
	if found {
		tmpTGZ := filepath.Join(sessionRoot, "profile.tgz")
		if err := os.WriteFile(tmpTGZ, data, 0o644); err != nil {
			return CreateOutput{}, err
		}
		if err := profile.UnpackTGZToDir(tmpTGZ, profileDir); err != nil {
			return CreateOutput{}, err
		}
		if strings.TrimSpace(version) != "" {
			resolvedVersion = strings.TrimSpace(version)
		}
	}

	out = CreateOutput{
		RuntimeSessionID: rid,
		CDPWsURL:         m.cdpBaseURL + "/" + rid,
		LeaseID:          leaseID,
		ResolvedVersion:  resolvedVersion,
	}

	now := m.now().UTC()
	m.mu.Lock()
	m.sessions[rid] = runtimeSession{
		ProfileTransfer:  input.ProfileTransfer,
		RuntimeSessionID: rid,
		ProfilePath:      profilePath,
		ProfileDir:       profileDir,
		Version:          resolvedVersion,
		LeaseID:          leaseID,
		TTLSeconds:       ttl,
		LastActiveAt:     now,
		ExpiresAt:        now.Add(time.Duration(ttl) * time.Second),
		Fingerprint:      fp,
		ProxyServer:      strings.TrimSpace(input.ProxyServer),
	}
	m.mu.Unlock()
	slog.Info("browser session lifecycle", "event", "created", "runtime_session_id", rid, "ttl_sec", ttl, "last_active_at", now, "expires_at", now.Add(time.Duration(ttl)*time.Second))
	return out, nil
}

// BeginSave fences browser recreation while keeping the closed profile available
// for upload retries. Closing/expiry still wins and prevents further saves.
func (m *manager) BeginSave(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.sessions[id]
	if !ok || current.Closing {
		return ErrSessionNotFound
	}
	if !current.Saving {
		current.Saving = true
		m.sessions[id] = current
		slog.Info("browser session lifecycle", "event", "save_started", "runtime_session_id", id)
	}
	return nil
}

func (m *manager) Commit(runtimeSessionID string, input CommitInput) (CommitOutput, error) {
	if strings.TrimSpace(runtimeSessionID) == "" {
		return CommitOutput{}, ErrInvalidRequest
	}

	m.mu.Lock()
	s, ok := m.sessions[runtimeSessionID]
	m.mu.Unlock()
	if !ok || s.Closing {
		return CommitOutput{}, ErrSessionNotFound
	}

	if input.IfMatchVersion != "" && input.IfMatchVersion != s.Version {
		return CommitOutput{}, profile.ErrVersionConflict
	}
	if err := profile.ValidateCandidatePrefix(s.ProfilePath, input.CandidatePrefix); err != nil {
		return CommitOutput{}, err
	}
	if err := m.BeginSave(runtimeSessionID); err != nil {
		return CommitOutput{}, err
	}
	start := time.Now()
	tmpTGZ := filepath.Join(filepath.Dir(s.ProfileDir), "upload.tgz")
	if err := profile.PackDirToTGZ(s.ProfileDir, tmpTGZ); err != nil {
		return CommitOutput{}, err
	}
	buf, err := os.ReadFile(tmpTGZ)
	if err != nil {
		return CommitOutput{}, err
	}

	target := profile.CandidatePath(input.CandidatePrefix, buf)
	ctx := input.Context
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	newVersion, err := m.store.PutImmutable(ctx, target, buf)
	if err != nil {
		return CommitOutput{}, err
	}
	// The loaded path/version remain unchanged: only Host can publish this candidate.

	return CommitOutput{
		ProfilePath: target,
		NewVersion:  newVersion,
		Bytes:       int64(len(buf)),
		DurationMs:  time.Since(start).Milliseconds(),
	}, nil
}

func normalizeProfilePath(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", ErrInvalidRequest
	}
	if strings.Contains(trimmed, "://") {
		return "", ErrInvalidRequest
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", ErrInvalidRequest
	}
	key := strings.Trim(trimmed, "/")
	if key == "" {
		return "", ErrInvalidRequest
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", ErrInvalidRequest
		}
	}
	cleanKey := path.Clean(key)
	if cleanKey == "." || cleanKey == ".." || strings.HasPrefix(cleanKey, "../") || path.IsAbs(cleanKey) {
		return "", ErrInvalidRequest
	}
	if !strings.HasSuffix(cleanKey, "profile.tgz") {
		return "", ErrInvalidRequest
	}
	return "/" + cleanKey, nil
}

// MarkClosing fences all future lookups and renewals before browser cleanup.
// It preserves the profile and ownership until explicit deletion succeeds.
func (m *manager) MarkClosing(runtimeSessionID string) error {
	if strings.TrimSpace(runtimeSessionID) == "" {
		return ErrInvalidRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, ok := m.sessions[runtimeSessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if !current.Closing {
		current.Closing = true
		m.sessions[runtimeSessionID] = current
		slog.Info("browser session lifecycle", "event", "closing", "runtime_session_id", runtimeSessionID)
	}
	return nil
}

func (m *manager) Delete(runtimeSessionID string) error {
	if strings.TrimSpace(runtimeSessionID) == "" {
		return ErrInvalidRequest
	}

	m.mu.Lock()
	s, ok := m.sessions[runtimeSessionID]
	if !ok {
		m.mu.Unlock()
		return ErrSessionNotFound
	}
	s.Closing = true
	m.sessions[runtimeSessionID] = s
	m.mu.Unlock()

	if err := os.RemoveAll(filepath.Dir(s.ProfileDir)); err != nil {
		slog.Error("browser session lifecycle", "event", "profile_delete_failed", "runtime_session_id", runtimeSessionID)
		return err
	}
	m.mu.Lock()
	delete(m.sessions, runtimeSessionID)
	m.mu.Unlock()
	slog.Info("browser session lifecycle", "event", "deleted", "runtime_session_id", runtimeSessionID)
	return nil
}

func (m *manager) Get(runtimeSessionID string) (SessionInfo, error) {
	if strings.TrimSpace(runtimeSessionID) == "" {
		return SessionInfo{}, ErrInvalidRequest
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[runtimeSessionID]
	if !ok || s.Closing {
		return SessionInfo{}, ErrSessionNotFound
	}
	return sessionInfoFromRuntime(s), nil
}

func (m *manager) Touch(runtimeSessionID string, reason string) error {
	if strings.TrimSpace(runtimeSessionID) == "" {
		return ErrInvalidRequest
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[runtimeSessionID]
	if !ok || s.Closing {
		return ErrSessionNotFound
	}
	now := m.now().UTC()
	s.LastActiveAt = now
	s.ExpiresAt = now.Add(time.Duration(s.TTLSeconds) * time.Second)
	m.sessions[runtimeSessionID] = s
	slog.Info("browser session lifecycle", "event", "renewed", "runtime_session_id", runtimeSessionID, "reason", reason, "ttl_sec", s.TTLSeconds, "last_active_at", s.LastActiveAt, "expires_at", s.ExpiresAt)
	return nil
}

func (m *manager) ClaimExpired(now time.Time, excluded ...string) []SessionInfo {
	now = now.UTC()
	m.mu.Lock()
	defer m.mu.Unlock()

	expired := []SessionInfo{}
	for id, s := range m.sessions {
		if slices.Contains(excluded, id) || s.Closing || now.Before(s.ExpiresAt) {
			continue
		}
		s.Closing = true
		slog.Info("browser session lifecycle", "event", "expiry_claimed", "runtime_session_id", id, "ttl_sec", s.TTLSeconds, "last_active_at", s.LastActiveAt, "expires_at", s.ExpiresAt, "observed_at", now)
		m.sessions[id] = s
		expired = append(expired, sessionInfoFromRuntime(s))
	}
	return expired
}

func normalizeTTLSeconds(ttl int) int {
	if ttl <= 0 {
		return 900
	}
	return ttl
}

func sessionInfoFromRuntime(s runtimeSession) SessionInfo {
	return SessionInfo{
		Saving:           s.Saving,
		ProfileTransfer:  s.ProfileTransfer,
		RuntimeSessionID: s.RuntimeSessionID,
		ProfilePath:      s.ProfilePath,
		ProfileDir:       s.ProfileDir,
		Version:          s.Version,
		LeaseID:          s.LeaseID,
		TTLSeconds:       s.TTLSeconds,
		LastActiveAt:     s.LastActiveAt,
		ExpiresAt:        s.ExpiresAt,
		Fingerprint:      s.Fingerprint,
		ProxyServer:      s.ProxyServer,
	}
}

// WithExclusiveProfile prevents new sessions while a temporary profile copy is
// inspected or imported. Existing sessions (including agent sessions) reject it.
func (m *manager) WithExclusiveProfile(input CreateInput, fn func(string) error) error {
	path, err := normalizeProfilePath(input.ProfilePath)
	if err != nil {
		return err
	}
	unlock := m.lockProfile(path)
	defer unlock()
	m.mu.Lock()
	for _, s := range m.sessions {
		if s.ProfilePath == path {
			m.mu.Unlock()
			return fmt.Errorf("profile is in use; close all browser sessions and retry profile transfer")
		}
	}
	m.mu.Unlock()
	input.ProfileTransfer = true
	out, err := m.create(input)
	if err != nil {
		return err
	}
	callbackErr := fn(out.RuntimeSessionID)
	if errors.Is(callbackErr, ErrCleanupIncomplete) {
		m.mu.Lock()
		if current, exists := m.sessions[out.RuntimeSessionID]; exists {
			current.Closing = true
			m.sessions[out.RuntimeSessionID] = current
		}
		m.mu.Unlock()
		slog.Error("browser session lifecycle", "event", "profile_transfer_cleanup_failed", "runtime_session_id", out.RuntimeSessionID, "action", "quarantined")
		return callbackErr
	}
	return errors.Join(callbackErr, m.Delete(out.RuntimeSessionID))
}

type profileLock struct {
	mu   sync.Mutex
	refs int
}

func (m *manager) lockProfile(path string) func() {
	path = strings.TrimSpace(path)
	m.mu.Lock()
	if m.profileLocks == nil {
		m.profileLocks = map[string]*profileLock{}
	}
	entry := m.profileLocks[path]
	if entry == nil {
		entry = &profileLock{}
		m.profileLocks[path] = entry
	}
	entry.refs++
	m.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		m.mu.Lock()
		defer m.mu.Unlock()
		entry.refs--
		if entry.refs == 0 {
			delete(m.profileLocks, path)
		}
	}
}
