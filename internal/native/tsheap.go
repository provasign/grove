package native

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
)

// The one-shot TypeScript process ran with Node's default heap limit (about
// 4 GB on a machine with 16 GB or more, less on smaller ones) and nothing a
// user set reached it: the subprocess environment is an allowlist, so
// NODE_OPTIONS is dropped. A monorepo whose largest project needs more died
// with "heap out of memory" (2026-12-23). The limit is now half the memory
// this process may use, between tsHeapMinMB and tsHeapMaxMB, or
// GROVE_TS_HEAP_MB when set. It is a ceiling, not a reservation.
const (
	tsHeapMinMB = 2048
	tsHeapMaxMB = 16384
)

// tsHeapMB is the V8 old-space limit for the one-shot TypeScript process in
// MB, 0 for Node's default (memory size unknown).
func tsHeapMB() int64 {
	return tsHeapMBFor(os.Getenv("GROVE_TS_HEAP_MB"), systemMemoryBytes())
}

func tsHeapMBFor(override string, memBytes uint64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(override), 10, 64); err == nil && v > 0 {
		return v
	}
	if memBytes == 0 {
		return 0
	}
	mb := int64(memBytes>>20) / 2
	if mb < tsHeapMinMB {
		mb = tsHeapMinMB
	}
	if mb > tsHeapMaxMB {
		mb = tsHeapMaxMB
	}
	return mb
}

// tsNodeArgs is the argument list of the one-shot TypeScript process.
func tsNodeArgs(heapMB int64) []string {
	if heapMB <= 0 {
		return []string{"-e", tsScriptLoader}
	}
	return []string{"--max-old-space-size=" + strconv.FormatInt(heapMB, 10), "-e", tsScriptLoader}
}

const tsProjectMarker = "@@GROVE_TS_PROJECT "

// tsSplitProgress removes the per-project progress lines the one-shot
// script writes to stderr and returns the rest, with the last project
// announced (config path and file count; "" and 0 when none was).
func tsSplitProgress(stderr string) (rest, project string, files int) {
	if !strings.Contains(stderr, tsProjectMarker) {
		return stderr, "", 0
	}
	var kept []string
	for _, line := range strings.Split(stderr, "\n") {
		if !strings.HasPrefix(line, tsProjectMarker) {
			kept = append(kept, line)
			continue
		}
		var pair []any
		if json.Unmarshal([]byte(strings.TrimPrefix(line, tsProjectMarker)), &pair) == nil && len(pair) == 2 {
			if name, ok := pair[0].(string); ok {
				project = name
			}
			if n, ok := pair[1].(float64); ok {
				files = int(n)
			}
		}
	}
	return strings.Join(kept, "\n"), project, files
}

// tsOutOfMemory reports a Node child that died at its heap limit, in the
// user's terms: the limit, the project it was in, and the setting that
// raises the limit. The generic message ("language service bootstrap
// failed") sent people to check `tsc --noEmit`, which passes.
func tsOutOfMemory(output string, heapMB int64, project string, files int) (string, bool) {
	if !strings.Contains(output, "heap out of memory") {
		return "", false
	}
	limit := "Node's default heap limit"
	next := int64(8192)
	if heapMB > 0 {
		limit = fmt.Sprintf("a %d MB heap limit", heapMB)
		next = heapMB * 2
	}
	msg := "typescript analysis ran out of memory at " + limit
	if project != "" {
		msg += fmt.Sprintf(" in project %s (%d files)", project, files)
	}
	return msg + fmt.Sprintf("; set GROVE_TS_HEAP_MB to raise it (for example GROVE_TS_HEAP_MB=%d)", next), true
}

// tsLastCacheSheds is how many times the last one-shot run emptied its
// parsed-file cache under memory pressure. Tests read it.
var tsLastCacheSheds atomic.Int64
