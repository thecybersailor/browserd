package controller

import (
	"browserd/internal/types"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Only external requests acquire this guard: evaluate's native PageTool bridge
// runs inside its owning request and must never re-enter it.
type sessionOperationGuard struct {
	mu   sync.Mutex
	busy map[string]*sessionOperation
}
type sessionOperation struct {
	name        string
	startedAt   time.Time
	cleanupOnly bool
}

func (g *sessionOperationGuard) tryAcquire(id, operation string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if op, exists := g.busy[id]; exists && (!op.cleanupOnly || operation != "delete_session") {
		slog.Info("browser session lifecycle", "event", "operation_rejected_busy", "runtime_session_id", id, "operation", operation, "busy_operation", op.name, "busy_since", op.startedAt)
		return nil, false
	}
	if g.busy == nil {
		g.busy = make(map[string]*sessionOperation)
	}
	g.busy[id] = &sessionOperation{name: operation, startedAt: time.Now()}
	slog.Info("browser session lifecycle", "event", "operation_started", "runtime_session_id", id, "operation", operation)
	return g.releaseFunc(id, g.busy[id]), true
}
func (g *sessionOperationGuard) releaseFunc(id string, owner *sessionOperation) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			op, exists := g.busy[id]
			if !exists || op != owner || op.cleanupOnly {
				return
			}
			delete(g.busy, id)
			slog.Info("browser session lifecycle", "event", "operation_finished", "runtime_session_id", id, "operation", op.name, "elapsed_ms", time.Since(op.startedAt).Milliseconds())
		})
	}
}

// Failed termination keeps normal commands excluded, but permits an explicit
// DELETE to recheck cleanup. It never grants deletion over an active operation.
func (g *sessionOperationGuard) quarantine(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	op, ok := g.busy[id]
	if ok {
		op.cleanupOnly = true
		g.busy[id] = op
	}
}

func (h *SessionController) beginOperation(w http.ResponseWriter, id, operation string) (func(), bool) {
	release, ok := h.operations.tryAcquire(id, operation)
	if !ok {
		types.WriteErr(w, http.StatusConflict, "SESSION_BUSY", h.busyMessage(id))
	}
	return release, ok
}

func (h *SessionController) busyMessage(id string) string {
	if h.tasks != nil {
		if task, ok := h.tasks.ActiveForSession(id); ok {
			return fmt.Sprintf("%s is %s (%d ms); this request did not execute; watch POST /v1/tasks/%s/watch or cancel POST /v1/tasks/%s/cancel before taking control", task.Info.Operation, task.Info.Stage, task.Info.ElapsedMs, task.BrowserdTaskID, task.BrowserdTaskID)
		}
	}
	return "another operation is active or cleanup is incomplete; this request did not execute; after failed cleanup, retry DELETE for this session"
}
