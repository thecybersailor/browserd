package runtime

import (
	"fmt"
	"testing"
)

func TestSnapshotHistoryDoesNotGrowWithEveryCapture(t *testing.T) {
	s := NewState()
	for i := 0; i < 100; i++ {
		refs := map[string]RefState{}
		for j := 0; j < 100; j++ {
			r := fmt.Sprintf("%d-%d", i, j)
			refs[r] = RefState{Ref: r}
		}
		s.ReplaceSnapshot("rt", SnapshotState{SnapshotID: fmt.Sprint(i), Refs: refs})
	}
	if n := len(s.snapshots["rt"].stale); n > 4096 {
		t.Fatalf("retained %d stale refs", n)
	}
}
