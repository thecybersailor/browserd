package tasks

import (
	"context"
	"fmt"
	sdk "github.com/thecybersailor/browserd-client-go/pkg/browserd"
	"testing"
	"time"
)

func TestCompletedTasksDoNotConsumeExecutionCapacity(t *testing.T) {
	m := New()
	for i := 0; i < maxTasks+1; i++ {
		sub, err := m.Submit(Input{SessionID: "rt", Control: sdk.TaskControl{RequestID: fmt.Sprint(i)}, Run: func(context.Context) (any, error) { return true, nil }})
		if err != nil {
			t.Fatalf("completed=%d active=0: %v", i, err)
		}
		task, err := m.Watch(context.Background(), sub.BrowserdTaskID, 1000)
		if err != nil || task.State != sdk.TaskSucceeded {
			t.Fatalf("%+v %v", task, err)
		}
	}
}

func TestEvictedResultDoesNotReplayRequest(t *testing.T) {
	m := New()
	runs := 0
	first := Input{SessionID: "rt", Control: sdk.TaskControl{RequestID: "original"}, Run: func(context.Context) (any, error) { runs++; return true, nil }}
	sub, err := m.Submit(first)
	if err != nil {
		t.Fatal(err)
	}
	m.Watch(context.Background(), sub.BrowserdTaskID, 1000)
	m.mu.Lock()
	for i := 0; i < maxRetainedResults; i++ {
		id := fmt.Sprint(i)
		m.entries[id] = &entry{finished: time.Now(), task: sdk.Task{Info: sdk.TaskInfo{Result: []byte(`true`)}}}
	}
	m.trimResultsLocked()
	m.mu.Unlock()
	again, err := m.Submit(first)
	if err != nil || again != sub || runs != 1 {
		t.Fatalf("replayed: %+v %v runs=%d", again, err, runs)
	}
	if _, err := m.Watch(context.Background(), sub.BrowserdTaskID, 0); err == nil {
		t.Fatal("evicted observation reported as a successful empty result")
	}
}
func TestResultBytesStayWithinBudget(t *testing.T) {
	m := New()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 0; i < 10; i++ {
		m.entries[fmt.Sprint(i)] = &entry{finished: time.Now(), task: sdk.Task{Info: sdk.TaskInfo{Result: make([]byte, 8<<20)}}}
	}
	m.trimResultsLocked()
	bytes := 0
	for _, e := range m.entries {
		bytes += len(e.task.Info.Result)
	}
	if bytes > maxRetainedBytes {
		t.Fatalf("retained bytes=%d", bytes)
	}
}
