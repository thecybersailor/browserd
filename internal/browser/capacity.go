package browser

import (
	"errors"
	"os"
	"strconv"
	"strings"
)

var ErrBrowserCapacity = errors.New("browser resident capacity reached; close an existing session before creating another")

// Cold-start CPU admission is separate from resident admission. Reserve memory
// AND Linux tasks (threads count against pids.max), so a process can fail fast
// before Chromium exhausts either cgroup budget. These conservative reservations
// are admission policy, not a guarantee about an arbitrary site's peak usage.
func defaultBrowserCapacity() int {
	memory, _ := os.ReadFile("/sys/fs/cgroup/memory.max")
	pids, _ := os.ReadFile("/sys/fs/cgroup/pids.max")
	return browserCapacityForLimits(string(memory), string(pids))
}
func browserCapacityForLimits(memory, pids string) int {
	limit := 16
	for _, budget := range []struct {
		raw                  string
		overhead, perBrowser int64
	}{
		{memory, 128 << 20, 768 << 20},
		{pids, 32, 112},
	} {
		total, err := strconv.ParseInt(strings.TrimSpace(budget.raw), 10, 64)
		if err != nil {
			continue
		}
		count := (total - budget.overhead) / budget.perBrowser
		if count < 1 {
			count = 1
		}
		if count < int64(limit) {
			limit = int(count)
		}
	}
	return limit
}
