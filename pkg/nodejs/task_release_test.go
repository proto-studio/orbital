package nodejs

import (
	"path/filepath"
	"runtime/debug"
	"strconv"
	"testing"

	"proto.zip/studio/orbital/pkg/runtime"
)

// A finished fs call releases what it passed to JavaScript, rather than leaving it to Go's
// garbage collector, which is off here: a finalizer for each value made fs.stat about 40%
// slower.
func TestFSCallsReleaseTheirValues(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	missing := strconv.Quote(filepath.Join(t.TempDir(), "missing"))
	for name, call := range map[string]string{
		"stat":        `fs.stat('.', next)`,
		"fstat":       `fs.fstat(fd, next)`,
		"failed stat": `fs.stat(` + missing + `, next)`,
	} {
		t.Run(name, func(t *testing.T) {
			inst, err := New(hostAccess(&runtime.Config{MaxOpenFiles: -1}))
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Runtime.Dispose()
			handles := func(calls int) uint64 {
				t.Helper()
				runIn(t, inst, `(() => {
	const fs = require('fs');
	const fd = fs.openSync('helpers_test.go');
	let left = `+strconv.Itoa(calls)+`;
	const next = () => { if (left-- > 0) `+call+`; else { fs.closeSync(fd); done({}); } };
	next();
})();`)
				stats, err := inst.Runtime.Isolate().GetHeapStatistics()
				if err != nil {
					t.Fatal(err)
				}
				return stats.UsedGlobalHandlesSize
			}
			before := handles(10)
			// About 450 bytes a call are the arguments of the Go functions it calls, which
			// may keep them, so those do wait for the garbage collector.
			if perCall := (handles(1010) - before) / 1000; perCall > 650 {
				t.Errorf("each call left %d bytes of handles", perCall)
			}
		})
	}
}
