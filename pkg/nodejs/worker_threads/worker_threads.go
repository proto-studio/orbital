// Package worker_threads implements Node's worker_threads with real,
// isolate-backed workers.
//
// Each Worker runs on its own goroutine with its own V8 isolate + runtime +
// event loop (created by the provider bound to the module). Parent and worker never share V8
// values; messages are serialized to JSON inside the owning isolate and handed
// across goroutines as plain strings over Go channels, then re-parsed and
// dispatched on the receiving runtime's event loop. This keeps every isolate
// single-threaded while providing real cross-thread messaging.
package worker_threads

import (
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	goruntime "proto.zip/studio/orbital/pkg/runtime"
	"proto.zip/studio/orbital/pkg/v8"
)

//go:embed worker_threads.js
var workerThreadsJS string

// wtEvent is a worker->parent event carried over a Go channel.
type wtEvent struct {
	kind string // "online" | "message" | "error" | "codedError" | "thrown" | "exit"
	data string // JSON payload (message) or error text
	code int    // exit code
}

type worker struct {
	id         int
	target     string // absolute file path, or source when eval
	eval       bool
	workerData string // JSON
	toWorker   chan string
	fromWorker chan wtEvent
	terminate  chan struct{}
	termOnce   sync.Once
	resourceID uint64
	// slot gives back the worker's place under Config.MaxWorkers. startErr is set
	// instead when there was none. Both are set before the worker's goroutines start.
	slot     func()
	startErr error
	// limits is what the script asked for in resourceLimits, in Node's order
	// (maxYoungGenerationSizeMb, maxOldGenerationSizeMb, codeRangeSizeMb,
	// stackSizeMb); a value that isn't positive asks for nothing.
	limits [4]float64
}

// Close terminates the worker when its parent runtime is disposed.
func (wk *worker) Close() error {
	wk.termOnce.Do(func() { close(wk.terminate) })
	return nil
}

// WorkerThreads is the module instance for one runtime (parent or worker).
type WorkerThreads struct {
	rt         *goruntime.Runtime
	mu         sync.Mutex
	workers    map[int]*worker
	nextID     int
	dispatcher *v8.Value // parent-side JS event dispatcher
	provider   Provider
}

// Provider builds the runtime a worker runs on. It applies configure to the
// configuration it builds it from: configure lowers the heap limits to those the
// script asked for in the Worker's resourceLimits.
type Provider func(configure func(*goruntime.Config)) (*goruntime.Runtime, error)

// defaultStackSizeMb is the stack size Node gives a worker, in MiB. Workers here run
// on V8's own stack limit, so a worker's stackSizeMb only reports this, or the lower
// value the script asked for.
const defaultStackSizeMb = 4

// Node's errors for a worker that ran out of memory or couldn't be started.
const (
	outOfMemoryError = "ERR_WORKER_OUT_OF_MEMORY\nWorker terminated due to reaching memory limit: JS heap out of memory"
	initFailedError  = "ERR_WORKER_INIT_FAILED\nWorker initialization failure: "
)

// New creates a WorkerThreads module without a runtime provider: constructing a
// Worker throws because workers are unavailable.
func New() *WorkerThreads {
	return &WorkerThreads{workers: make(map[int]*worker)}
}

// NewWithProvider creates a WorkerThreads module whose workers run on runtimes
// built by provider. provider is called from the worker's goroutine, possibly
// after this module's runtime has been disposed, so it must not depend on that
// runtime; it should return a runtime configured as the module's owner intends.
func NewWithProvider(provider Provider) *WorkerThreads {
	return &WorkerThreads{workers: make(map[int]*worker), provider: provider}
}

// Name returns the module name.
func (w *WorkerThreads) Name() string {
	return "worker_threads"
}

// Register wires the native bridges and runs the JS surface.
func (w *WorkerThreads) Register(rt *goruntime.Runtime) error {
	w.rt = rt
	iso := rt.Isolate()
	ctx := rt.Context()

	// Only expose the spawn bridge (and therefore a working Worker class) when a
	// provider is available. Without it, worker_threads.js leaves Worker as a
	// throwing stub.
	if w.provider != nil {
		if err := w.setFunc(iso, ctx, "__wt_spawn", w.spawnFunc); err != nil {
			return err
		}
		if err := w.setFunc(iso, ctx, "__wt_post", w.postFunc); err != nil {
			return err
		}
		if err := w.setFunc(iso, ctx, "__wt_terminate", w.terminateFunc); err != nil {
			return err
		}
		if err := w.setFunc(iso, ctx, "__wt_set_dispatcher", w.setDispatcherFunc); err != nil {
			return err
		}
	}

	// V8's ValueSerializer, for sending a worker's thrown value to its parent the way
	// Node does. worker_threads.js takes both and removes them from the global object.
	if err := w.setFunc(iso, ctx, "__wt_serialize", serializeFunc); err != nil {
		return err
	}
	if err := w.setFunc(iso, ctx, "__wt_deserialize", deserializeFunc); err != nil {
		return err
	}

	if _, err := rt.RunScript(workerThreadsJS, "worker_threads.js"); err != nil {
		return err
	}
	return nil
}

func (w *WorkerThreads) setFunc(iso *v8.Isolate, ctx *v8.Context, name string, cb v8.FunctionCallback) error {
	tmpl, err := iso.NewFunctionTemplate(cb)
	if err != nil {
		return err
	}
	fn, err := tmpl.GetFunction(ctx)
	if err != nil {
		return err
	}
	return w.rt.SetGlobal(name, fn)
}

// ---- parent side ---------------------------------------------------------

func (w *WorkerThreads) setDispatcherFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) > 0 && args[0] != nil && args[0].IsFunction() {
		w.dispatcher = args[0]
	}
	return nil
}

// __wt_spawn(target, workerDataJson, isEval, young, old, codeRange, stack) -> id, the last
// four the resourceLimits the script asked for.
func (w *WorkerThreads) spawnFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	ctx := info.Context()
	args := info.Args()
	if len(args) < 1 {
		return ctx.NewInteger(0)
	}
	target := args[0].String()
	dataJSON := "null"
	if len(args) > 1 && args[1] != nil && !args[1].IsNull() && !args[1].IsUndefined() {
		dataJSON = args[1].String()
	}
	eval := len(args) > 2 && args[2] != nil && args[2].Boolean()
	var limits [4]float64
	for i := range limits {
		if len(args) > 3+i && args[3+i] != nil && args[3+i].IsNumber() {
			limits[i] = args[3+i].Number()
		}
	}

	w.mu.Lock()
	w.nextID++
	id := w.nextID
	wk := &worker{
		id:         id,
		target:     target,
		eval:       eval,
		workerData: dataJSON,
		toWorker:   make(chan string, 64),
		fromWorker: make(chan wtEvent, 64),
		terminate:  make(chan struct{}),
		limits:     limits,
	}
	w.workers[id] = wk
	w.mu.Unlock()
	wk.resourceID = w.rt.TrackResource(wk)
	if release, err := w.rt.StartIsolate(); err != nil {
		wk.startErr = err
	} else {
		wk.slot = release
	}

	// Keep the parent event loop alive while the worker runs.
	w.rt.EventLoop().AddPendingWork()

	// Parent-side pump: deliver worker events onto the parent event loop.
	go func() {
		for ev := range wk.fromWorker {
			e := ev
			w.rt.EventLoop().EnqueueMicrotask(func() {
				w.dispatchToParent(id, e)
			})
			if e.kind == "exit" {
				w.mu.Lock()
				delete(w.workers, id)
				w.mu.Unlock()
				w.rt.UntrackResource(wk.resourceID)
				w.rt.EventLoop().DonePendingWork()
			}
		}
	}()

	// Worker goroutine. The worker's runtime is disposed when runWorker returns, so its
	// place under Config.MaxWorkers is free before the script hears 'exit', as a Node
	// worker is gone by then.
	go func() {
		code := w.runWorker(wk)
		if wk.slot != nil {
			wk.slot()
		}
		wk.fromWorker <- wtEvent{kind: "exit", code: code}
		close(wk.fromWorker)
	}()

	return ctx.NewInteger(int64(id))
}

func (w *WorkerThreads) dispatchToParent(id int, e wtEvent) {
	if w.dispatcher == nil {
		return
	}
	ctx := w.rt.Context()
	idV := ctx.NewInteger(int64(id))
	kindV, _ := ctx.NewString(e.kind)
	dataV, _ := ctx.NewString(e.data)
	codeV := ctx.NewInteger(int64(e.code))
	w.rt.MakeCallback(w.dispatcher, nil, idV, kindV, dataV, codeV)
}

// __wt_post(id, msgJson)
func (w *WorkerThreads) postFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) < 2 {
		return nil
	}
	id := int(args[0].Integer())
	msg := args[1].String()
	w.mu.Lock()
	wk := w.workers[id]
	w.mu.Unlock()
	if wk == nil {
		return nil
	}
	select {
	case wk.toWorker <- msg:
	case <-wk.terminate:
	}
	return nil
}

// __wt_terminate(id)
func (w *WorkerThreads) terminateFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) < 1 {
		return nil
	}
	id := int(args[0].Integer())
	w.mu.Lock()
	wk := w.workers[id]
	w.mu.Unlock()
	if wk != nil {
		wk.Close()
	}
	return nil
}

// ---- worker side ---------------------------------------------------------

// runWorker runs the worker to completion and returns its exit code. It has disposed the
// worker's runtime by the time it returns; the caller then sends 'exit'.
func (w *WorkerThreads) runWorker(wk *worker) int {
	// Over Config.MaxWorkers the worker fails to start, as Node reports a worker it
	// couldn't set up: an 'error' with ERR_WORKER_INIT_FAILED, then 'exit'.
	if wk.startErr != nil {
		wk.fromWorker <- wtEvent{kind: "codedError", data: initFailedError + wk.startErr.Error()}
		return 1
	}

	wrt, err := w.provider(wk.configure)
	if err != nil {
		var oom *goruntime.OutOfMemoryError
		switch {
		case errors.As(err, &oom):
			// It ran out while it was being set up, as a Node worker can. Node's then
			// exits with 0, having never set a code of its own.
			wk.fromWorker <- wtEvent{kind: "codedError", data: outOfMemoryError}
			return 0
		case errors.Is(err, goruntime.ErrOutOfMemory):
			// The MemoryBudget had no room for its heap.
			wk.fromWorker <- wtEvent{kind: "codedError", data: initFailedError + err.Error()}
		default:
			wk.fromWorker <- wtEvent{kind: "error", data: err.Error()}
		}
		return 1
	}
	// Workers it starts count against the same cap.
	wrt.ShareIsolateLimit(w.rt)
	// The worker's sockets and files count against its parent's caps.
	wrt.ShareHandleLimits(w.rt)
	// The parent's CancelOpenFetches reaches the worker's.
	wrt.ShareOpenFetches(w.rt)
	limits := wk.effectiveLimits(wrt)

	// The pump below may call wrt.Kill, so it must be finished before the isolate
	// is disposed. Deferred calls run in reverse: stop the pump, then dispose.
	defer wrt.Dispose()
	workerDone := make(chan struct{})
	pumpDone := make(chan struct{})
	pumpStarted := false
	defer func() {
		close(workerDone)
		if pumpStarted {
			<-pumpDone
		}
	}()

	// Worker-side native bridges.
	_ = w.setWorkerFunc(wrt, "__wt_worker_send", func(info *v8.FunctionCallbackInfo) *v8.Value {
		a := info.Args()
		if len(a) > 0 && a[0] != nil {
			select {
			case wk.fromWorker <- wtEvent{kind: "message", data: a[0].String()}:
			case <-wk.terminate:
			}
		}
		return nil
	})
	_ = w.setWorkerFunc(wrt, "__wt_worker_ref", func(info *v8.FunctionCallbackInfo) *v8.Value {
		a := info.Args()
		if len(a) > 0 && a[0] != nil && a[0].Boolean() {
			wrt.EventLoop().AddPendingWork()
		} else {
			wrt.EventLoop().DonePendingWork()
		}
		return nil
	})

	// Initialize parentPort / workerData inside the worker.
	initCode := fmt.Sprintf("__wt_init_worker(%s, %s);", jsStringLiteral(wk.workerData), jsStringLiteral(limits))
	if _, err := wrt.RunScript(initCode, "worker_bootstrap.js"); err != nil {
		if wrt.OutOfMemory() {
			// Still setting up: as above, Node's worker exits with 0.
			wk.fromWorker <- wtEvent{kind: "codedError", data: outOfMemoryError}
			return 0
		}
		wk.fromWorker <- wtEvent{kind: "error", data: err.Error()}
		return 1
	}
	deliverFn, _ := wrt.GetGlobal("__wt_deliver")
	// Taken before the entry runs, so the worker's own code cannot replace it.
	serializeFn, _ := wrt.GetGlobal("__wt_serialize_thrown")

	// Incoming-message pump + termination watcher.
	pumpStarted = true
	go func() {
		defer close(pumpDone)
		for {
			select {
			case <-workerDone:
				return
			case <-wk.terminate:
				wrt.Kill("terminated")
				return
			case msg, ok := <-wk.toWorker:
				if !ok {
					return
				}
				m := msg
				wrt.EventLoop().EnqueueMicrotask(func() {
					if deliverFn == nil || !deliverFn.IsFunction() {
						return
					}
					s, _ := wrt.Context().NewString(m)
					wrt.MakeCallback(deliverFn, nil, s)
				})
			}
		}
	}()

	wk.fromWorker <- wtEvent{kind: "online", data: limits}

	// Resolve and run the entry.
	source := wk.target
	origin := "[worker eval]"
	filename := "[worker eval]"
	dirname := "."
	if !wk.eval {
		// The entry is read through the configured filesystem, like any other file
		// the program opens, so an injected sandbox applies to it. Node looks it up
		// first, and reports one it can't stat, missing or refused, as not found.
		if _, statErr := wrt.Filesystem().Stat(wk.target); statErr != nil {
			wk.fromWorker <- wtEvent{kind: "codedError", data: "MODULE_NOT_FOUND\nCannot find module '" + wk.target + "'"}
			return 1
		}
		data, readErr := goruntime.ReadFileLimited(wrt.Filesystem(), wk.target, goruntime.MaxSourceSize)
		var tooLarge *goruntime.FileTooLargeError
		if errors.As(readErr, &tooLarge) {
			// Node reads the entry into one string, and fails one too large for that
			// with ERR_STRING_TOO_LONG.
			wk.fromWorker <- wtEvent{kind: "codedError", data: "ERR_STRING_TOO_LONG\n" + goruntime.StringTooLongMessage}
			return 1
		}
		if readErr != nil {
			wk.fromWorker <- wtEvent{kind: "error", data: readErr.Error()}
			return 1
		}
		source = string(data)
		origin = wk.target
		filename = wk.target
		dirname = filepath.Dir(wk.target)
	}

	pathSetup := fmt.Sprintf(
		"globalThis.__filename=%s; globalThis.__dirname=%s; if(typeof module!=='undefined'){module.filename=%s;module.id=%s;}",
		jsStringLiteral(filename), jsStringLiteral(dirname),
		jsStringLiteral(filename), jsStringLiteral(filename),
	)
	_, _ = wrt.RunScript(pathSetup, "worker_paths.js")

	code := 0
	var exit *goruntime.ExitError
	_, runErr := wrt.Run(source, origin)
	if runErr == nil && !wrt.IsKilled() {
		// The worker ran out of work. As in Node, its 'exit' listeners run and it exits
		// with process.exitCode, which --unhandled-rejections=warn-with-error-code sets.
		var threw bool
		var thrown string
		var thrownValue *v8.Value
		code, threw, thrown, thrownValue, runErr = finishWorker(wrt)
		if threw {
			// The parent gets the value itself, as for any other exception a worker throws.
			ev := wtEvent{kind: "error", data: thrown}
			if data, ok := serializeThrown(wrt, serializeFn, thrownValue); ok {
				ev = wtEvent{kind: "thrown", data: data}
			}
			wk.fromWorker <- ev
		}
	}
	if wrt.OutOfMemory() {
		// As Node stops a worker whose heap reaches its limit: an 'error', then 'exit'
		// with 1. Here the heap may also have been unable to grow from the MemoryBudget.
		wk.fromWorker <- wtEvent{kind: "codedError", data: outOfMemoryError}
		code = 1
	} else if errors.As(runErr, &exit) {
		// process.exit() in a worker ends only the worker, with that code and no error.
		code = exit.Code
	} else if runErr != nil {
		if !wrt.IsKilled() {
			ev := wtEvent{kind: "error", data: runErr.Error()}
			code = 1
			// The 7 for a throwing handler is a whole process's exit code, and Node's
			// workers report 1 for it.
			var uncaught *goruntime.UncaughtError
			if errors.As(runErr, &uncaught) {
				if !uncaught.HandlerThrew {
					code = uncaught.ExitCode
				}
				if data, ok := serializeThrown(wrt, serializeFn, uncaught.Thrown); ok {
					ev = wtEvent{kind: "thrown", data: data}
				}
			}
			wk.fromWorker <- ev
		}
	}
	return code
}

// configure lowers a worker's heap limits to those its script asked for. They can only
// lower the limits the worker would have had: its configuration's, made smaller still
// to fit the MemoryBudget when the worker starts.
func (wk *worker) configure(cfg *goruntime.Config) {
	opts := &cfg.IsolateOptions
	opts.CapYoungGenerationSizeInBytes = lowerCap(opts.CapYoungGenerationSizeInBytes, mbToBytes(wk.limits[0]))
	opts.CapOldGenerationSizeInBytes = lowerCap(opts.CapOldGenerationSizeInBytes, mbToBytes(wk.limits[1]))
}

// lowerCap answers the lower of two caps, where 0 is none, so the script's can't raise
// one the configuration set.
func lowerCap(configured, asked uint64) uint64 {
	if asked == 0 || (configured != 0 && configured < asked) {
		return configured
	}
	return asked
}

// effectiveLimits answers the worker's limits as Node reports them in resourceLimits, in
// Node's order, as numbers separated by commas: the ones its heap was made with, which with
// a MemoryBudget are what the budget had room for then. The budget is shared, so the worker
// may still run out before it reaches them. A code range the script asked for may be
// Infinity, which JSON can't carry, so they're written as JavaScript's Number reads them.
func (wk *worker) effectiveLimits(wrt *goruntime.Runtime) string {
	limits := wrt.Isolate().Limits()
	stack := float64(defaultStackSizeMb)
	if s := wk.limits[3]; s > 0 && s < stack {
		stack = s
	}
	// V8 shares one code range between every isolate (pointer compression's cage),
	// set up by the first, so a worker's can't be limited. Like the stack, it's
	// reported as Node reports it: what the script asked for, or 0 for the default.
	codeRange := 0.0
	if c := wk.limits[2]; c > 0 {
		codeRange = c
	}
	values := []float64{
		float64(limits.MaxYoungGenerationSizeInBytes) / (1 << 20),
		float64(limits.MaxOldGenerationSizeInBytes) / (1 << 20),
		codeRange,
		stack,
	}
	parts := make([]string, len(values))
	for i, v := range values {
		if math.IsInf(v, 1) {
			parts[i] = "Infinity"
		} else {
			parts[i] = strconv.FormatFloat(v, 'g', -1, 64)
		}
	}
	return strings.Join(parts, ",")
}

// mbToBytes converts a resourceLimits value in MiB to bytes: 0 for one that asks for nothing
// (not positive, or NaN), and at least 1 for any that does.
func mbToBytes(mb float64) uint64 {
	if !(mb > 0) {
		return 0
	}
	b := mb * (1 << 20)
	if b >= 1<<63 {
		return 1 << 63
	}
	if b < 1 {
		return 1
	}
	return uint64(b)
}

// serializeFunc implements __wt_serialize(value, bufferPrototype): the value serialized by
// V8, as base64, or a thrown DataCloneError.
func serializeFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	ctx := info.Context()
	args := info.Args()
	if len(args) < 2 {
		return ctx.Throw("__wt_serialize needs a value and Buffer.prototype")
	}
	data, err := ctx.SerializeValue(args[0], args[1])
	if err != nil {
		if errors.Is(err, v8.ErrExecutionTerminated) {
			return nil
		}
		return ctx.Throw(err.Error())
	}
	s, _ := ctx.NewString(base64.StdEncoding.EncodeToString(data))
	return s
}

// deserializeFunc implements __wt_deserialize(base64, bufferPrototype).
func deserializeFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	ctx := info.Context()
	args := info.Args()
	if len(args) < 2 {
		return ctx.Throw("__wt_deserialize needs data and Buffer.prototype")
	}
	data, err := base64.StdEncoding.DecodeString(args[0].String())
	if err != nil {
		return ctx.Throw("Unable to deserialize cloned data.")
	}
	value, err := ctx.DeserializeValue(data, args[1])
	if err != nil {
		if errors.Is(err, v8.ErrExecutionTerminated) {
			return nil
		}
		return ctx.Throw(err.Error())
	}
	return value
}

// serializeThrown encodes the value that ended a worker for the parent's 'error' event, in
// the worker's context while it is still alive.
func serializeThrown(wrt *goruntime.Runtime, fn, thrown *v8.Value) (string, bool) {
	if fn == nil || !fn.IsFunction() || wrt.IsKilled() {
		return "", false
	}
	if thrown == nil {
		thrown = wrt.Context().Undefined()
	}
	result, err := fn.Call(nil, thrown)
	if err != nil || result == nil || !result.IsString() {
		return "", false
	}
	return result.String(), true
}

// finishWorker ends a worker that ran out of work: it emits 'exit' with process.exitCode
// and returns the code, or what ended the runtime if a listener called process.exit. As in
// Node, an exception from an 'exit' listener is reported to the parent and the exit code
// stays what it was; threw says one was thrown, and thrown is its text.
func finishWorker(wrt *goruntime.Runtime) (code int, threw bool, thrown string, thrownValue *v8.Value, err error) {
	result, runErr := wrt.RunScript(`(function () {
		var p = globalThis.process;
		if (!p || typeof p.emit !== 'function') return [0, false];
		var threw = false;
		var thrown = '';
		var value;
		if (!p._exiting) {
			p._exiting = true;
			try {
				p.emit('exit', Number(p.exitCode) || 0);
			} catch (e) {
				threw = true;
				value = e;
				try {
					thrown = e && typeof e.stack === 'string' ? e.stack : String(e);
				} catch (e2) {
					thrown = 'Error: an exit listener threw';
				}
			}
		}
		var code = Number(p.exitCode) || 0;
		return [code, threw, thrown, value];
	})()`, "[worker exit]")
	if ended := wrt.Ended(); ended != nil {
		return 0, false, "", nil, ended
	}
	if runErr != nil || result == nil {
		return 0, false, "", nil, nil
	}
	if v, e := result.GetIndex(0); e == nil && v != nil {
		code = int(v.Integer())
	}
	if v, e := result.GetIndex(1); e == nil && v != nil {
		threw = v.Boolean()
	}
	if v, e := result.GetIndex(2); e == nil && v != nil && v.IsString() {
		thrown = v.String()
	}
	if v, e := result.GetIndex(3); e == nil && v != nil {
		thrownValue = v
	}
	return code, threw, thrown, thrownValue, nil
}

func (w *WorkerThreads) setWorkerFunc(wrt *goruntime.Runtime, name string, cb v8.FunctionCallback) error {
	iso := wrt.Isolate()
	ctx := wrt.Context()
	tmpl, err := iso.NewFunctionTemplate(cb)
	if err != nil {
		return err
	}
	fn, err := tmpl.GetFunction(ctx)
	if err != nil {
		return err
	}
	return wrt.SetGlobal(name, fn)
}

// jsStringLiteral returns a safe JS string literal (JSON-quoted) for src, so
// arbitrary paths / JSON payloads can be embedded into a RunScript snippet.
func jsStringLiteral(s string) string {
	var b []byte
	b = append(b, '"')
	for _, r := range s {
		switch r {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		case '\u2028':
			b = append(b, '\\', 'u', '2', '0', '2', '8')
		case '\u2029':
			b = append(b, '\\', 'u', '2', '0', '2', '9')
		default:
			if r < 0x20 {
				b = fmt.Appendf(b, "\\u%04x", r)
			} else {
				b = append(b, string(r)...)
			}
		}
	}
	b = append(b, '"')
	return string(b)
}
