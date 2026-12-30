package runtime

import (
	goruntime "runtime"
	"strings"
	"testing"
	"time"

	"proto.zip/studio/orbital/pkg/v8"
)

// What an event-loop task makes and drops is freed once Go collects it, whichever kind of
// task it is and whether Run or RunOnce runs it, and what it keeps stays usable.
func TestTaskValuesAreFreedOnceDropped(t *testing.T) {
	const size = 1 << 20
	for name, schedule := range map[string]func(el *EventLoop, fn func()){
		"microtask": func(el *EventLoop, fn func()) { el.EnqueueMicrotask(fn) },
		"tick":      func(el *EventLoop, fn func()) { el.EnqueueTick(fn) },
		"timer":     func(el *EventLoop, fn func()) { el.SetTimeout(fn, 0) },
		"immediate": func(el *EventLoop, fn func()) { el.SetImmediate(fn) },
	} {
		for driver, run := range map[string]func(el *EventLoop){
			"Run": func(el *EventLoop) { el.Run() },
			"RunOnce": func(el *EventLoop) {
				for el.RunOnce() {
				}
			},
		} {
			t.Run(name+"/"+driver, func(t *testing.T) {
				rt, err := New(DefaultConfig())
				if err != nil {
					t.Fatal(err)
				}
				defer rt.Dispose()

				var kept *v8.Value
				for i := range 20 {
					schedule(rt.EventLoop(), func() {
						v, err := rt.Context().NewString(strings.Repeat("x", size))
						if err != nil {
							t.Error(err)
						}
						if i == 0 {
							kept = v
						}
					})
				}
				run(rt.EventLoop())

				// Finalizers run on a goroutine of their own, so give them a moment.
				var used uint64
				for range 100 {
					goruntime.GC()
					time.Sleep(10 * time.Millisecond)
					schedule(rt.EventLoop(), func() {})
					run(rt.EventLoop())
					if err := rt.Isolate().RequestGarbageCollectionForTesting(v8.FullGarbageCollection); err != nil {
						t.Fatal(err)
					}
					stats, err := rt.Isolate().GetHeapStatistics()
					if err != nil {
						t.Fatal(err)
					}
					if used = stats.UsedHeapSize; used < 5*size {
						break
					}
				}
				if used >= 5*size {
					t.Errorf("%d MB still used after 20 tasks dropped 1 MB each", used>>20)
				}
				if got := len(kept.String()); got != size {
					t.Errorf("the value a task kept has %d characters, want %d", got, size)
				}
			})
		}
	}
}
