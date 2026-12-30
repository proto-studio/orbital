package runtime

import "sync"

// openFetches is what CancelOpenFetches reaches: the runtime's own fetch, and the workers
// and loader realms it started that are still running.
type openFetches struct {
	mu      sync.Mutex
	nextID  int
	cancels map[int]func() int
}

// add registers cancel until the returned remove is called.
func (o *openFetches) add(cancel func() int) (remove func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.cancels == nil {
		o.cancels = make(map[int]func() int)
	}
	id := o.nextID
	o.nextID++
	o.cancels[id] = cancel
	return func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		delete(o.cancels, id)
	}
}

// CancelOpenFetches cancels every fetch still waiting for its response or with a body not
// read to the end, here and in the workers and loader realms this runtime started, and
// returns how many there were. Each gives back its place under Config.MaxOpenSockets before
// this returns. Sockets, timers and files are left alone, and new fetches work afterwards.
//
// It suits an embedder that reuses a runtime, between one run and the next. It's safe to
// call from any goroutine, including while a script runs, and more than once.
//
// A script still waiting on a cancelled fetch, or that reads its body later, gets a
// TypeError. As with any failed fetch, a promise no one handles is an unhandled rejection,
// which ends the runtime by default the next time its event loop runs.
func (rt *Runtime) CancelOpenFetches() int {
	rt.fetches.mu.Lock()
	cancels := make([]func() int, 0, len(rt.fetches.cancels))
	for _, cancel := range rt.fetches.cancels {
		cancels = append(cancels, cancel)
	}
	rt.fetches.mu.Unlock()

	// Not under the lock: closing a body runs the HTTPClient's own code.
	count := 0
	for _, cancel := range cancels {
		count += cancel()
	}
	return count
}

// OnCancelOpenFetches registers cancel for CancelOpenFetches to call, from any goroutine.
// It cancels the requests a module has open and returns how many there were.
func (rt *Runtime) OnCancelOpenFetches(cancel func() int) {
	rt.fetches.add(cancel)
}

// ShareOpenFetches makes parent's CancelOpenFetches cancel rt's fetches too, until rt is
// disposed, as for a worker or loader realm parent starts.
func (rt *Runtime) ShareOpenFetches(parent *Runtime) {
	rt.leaveParentFetches = parent.fetches.add(rt.CancelOpenFetches)
}
