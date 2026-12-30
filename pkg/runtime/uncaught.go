package runtime

import (
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"proto.zip/studio/orbital/internal/v8dist"
	"proto.zip/studio/orbital/pkg/v8"
)

//go:embed uncaught.js
var uncaughtJS string

// uncaughtScriptName is what uncaught.js runs as.
const uncaughtScriptName = "node:internal/process/execution"

// UncaughtError is what ended a runtime when JavaScript threw, or left a promise rejected,
// and no handler took it. Node would print Message and exit with ExitCode. A library has no
// business doing either to its host, so the runtime stops and hands them to the embedder.
type UncaughtError struct {
	// Message is the text Node prints for the exception: its stack, for an Error.
	Message string
	// ExitCode is the code Node would exit with: 1, 7 if an 'uncaughtException' handler
	// threw, or whatever an 'exit' listener set process.exitCode to.
	ExitCode int
	// Origin is "uncaughtException" or "unhandledRejection".
	Origin string
	// HandlerThrew reports that the exception came from an 'uncaughtException' handler, which
	// is what the 7 means. A worker exits 1 in that case.
	HandlerThrew bool
	// Thrown is the value that ended the runtime, in the runtime's own context. It is only
	// usable until the runtime is disposed. Workers use it to hand the value to the parent.
	Thrown *v8.Value
	// Source is the header Node prints above Message: "file:line", that line, and carets
	// under where the exception was thrown, each followed by a newline. It is empty when
	// there is no place to show.
	Source string
	// SourceInline reports that the thrown value is not an error. Node then prints the
	// header after a blank line and right above the value, rather than above the error's
	// report with a blank line between.
	SourceInline bool
}

// Error returns the exception's text, without the header.
func (e *UncaughtError) Error() string {
	return e.Message
}

// Report returns everything Node prints to stderr for the exception: the source header,
// the exception, and a version line. Node ends with "Node.js <version>"; Orbital is not
// Node.js, so it names itself and its own version there.
func (e *UncaughtError) Report() string {
	var b strings.Builder
	if e.Source != "" && e.SourceInline {
		b.WriteString("\n")
		b.WriteString(e.Source)
	} else if e.Source != "" {
		b.WriteString(e.Source)
		b.WriteString("\n")
	}
	b.WriteString(e.Message)
	b.WriteString("\n")
	b.WriteString("\nOrbital ")
	b.WriteString(v8dist.ModuleVersion)
	b.WriteString("\n")
	return b.String()
}

// UnhandledRejectionModes are the values Config.UnhandledRejections accepts, as Node's
// --unhandled-rejections does. "" means "throw", Node's default.
var UnhandledRejectionModes = []string{"throw", "strict", "warn", "none", "warn-with-error-code"}

func validUnhandledRejections(mode string) bool {
	if mode == "" {
		return true
	}
	for _, m := range UnhandledRejectionModes {
		if m == mode {
			return true
		}
	}
	return false
}

// ExitError is what ended a runtime when JavaScript called process.exit(). Node would run
// the 'exit' listeners and then exit with Code. A library has no business ending its host,
// so the runtime runs the listeners, stops, and hands the code to the embedder.
type ExitError struct {
	// Code is the exit code: process.exit's argument, or process.exitCode as an 'exit'
	// listener left it.
	Code int
}

// Error describes the exit.
func (e *ExitError) Error() string {
	return fmt.Sprintf("process.exit(%d)", e.Code)
}

// uncaughtHandlers holds the functions uncaught.js returns.
type uncaughtHandlers struct {
	callback          *v8.Value
	trigger           *v8.Value
	rebuildThrown     *v8.Value
	processRejections *v8.Value
	bindProcess       *v8.Value
	markHandled       *v8.Value
	watchModule       *v8.Value
	runMain           *v8.Value
	runScheduledTicks *v8.Value
	queueMicrotask    *v8.Value
	beforeExit        *v8.Value
	// beginPlatformTask and endPlatformTask bracket each platform task.
	beginPlatformTask *v8.Value
	endPlatformTask   *v8.Value
	// mainBody is the native function runMain calls to run the main script.
	mainBody *v8.Value
}

// installUncaught sets up exception handling for a new runtime.
func (rt *Runtime) installUncaught() error {
	factory, err := rt.context.RunScript(uncaughtJS, uncaughtScriptName)
	if err != nil {
		return err
	}

	native, err := rt.context.NewObject()
	if err != nil {
		return err
	}
	callRecording, err := rt.context.CallRecordingFunction()
	if err != nil {
		return err
	}
	if err := native.Set("callRecording", callRecording); err != nil {
		return err
	}
	// keepSite keeps where callRecording's function threw for the exception the handlers
	// are about to get, and dropSite forgets it once they're done. Neither takes or returns
	// a value, so a handled exception leaves nothing behind.
	if err := rt.setNative(native, "keepSite", func(*v8.FunctionCallbackInfo) *v8.Value {
		rt.sites = append(rt.sites, rt.context.TakeExceptionPlace())
		return nil
	}); err != nil {
		return err
	}
	// placeOf keeps where an error was made, for a fatal exception nothing threw where it
	// is known, as a rejection. It must run before the error's stack is read: V8 then
	// no longer has the frames to place it with.
	if err := rt.setNative(native, "placeOf", func(info *v8.FunctionCallbackInfo) *v8.Value {
		rt.madePlace = nil
		if args := info.Args(); len(args) >= 1 {
			place := rt.context.PlaceOf(args[0])
			// Where JavaScript is running now, for a value with no place of its own: the
			// runtime's own code, which is no place to show.
			if place != nil && place.ResourceName != uncaughtScriptName {
				rt.madePlace = place
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := rt.setNative(native, "dropSite", func(*v8.FunctionCallbackInfo) *v8.Value {
		if n := len(rt.sites); n > 0 {
			rt.sites[n-1] = nil
			rt.sites = rt.sites[:n-1]
		}
		return nil
	}); err != nil {
		return err
	}
	if err := rt.setNative(native, "fatal", rt.fatalFunc); err != nil {
		return err
	}
	mode, err := rt.context.NewString(rt.unhandledRejections)
	if err != nil {
		return err
	}
	if err := native.Set("unhandledRejections", mode); err != nil {
		return err
	}
	if err := rt.setNative(native, "rejectionsPending", func(*v8.FunctionCallbackInfo) *v8.Value {
		rt.rejectionsPending = true
		return nil
	}); err != nil {
		return err
	}
	if err := rt.setNative(native, "runMicrotasks", func(*v8.FunctionCallbackInfo) *v8.Value {
		rt.context.PerformMicrotaskCheckpoint()
		return nil
	}); err != nil {
		return err
	}
	if err := rt.setNative(native, "scheduleTicks", func(*v8.FunctionCallbackInfo) *v8.Value {
		rt.eventLoop.EnqueueTick(rt.runScheduledTicks)
		return nil
	}); err != nil {
		return err
	}

	api, err := factory.Call(nil, native)
	if err != nil {
		return err
	}
	for name, dst := range map[string]**v8.Value{
		"callback":          &rt.uncaught.callback,
		"trigger":           &rt.uncaught.trigger,
		"rebuildThrown":     &rt.uncaught.rebuildThrown,
		"processRejections": &rt.uncaught.processRejections,
		"bindProcess":       &rt.uncaught.bindProcess,
		"markHandled":       &rt.uncaught.markHandled,
		"watchModule":       &rt.uncaught.watchModule,
		"runMain":           &rt.uncaught.runMain,
		"runScheduledTicks": &rt.uncaught.runScheduledTicks,
		"queueMicrotask":    &rt.uncaught.queueMicrotask,
		"beforeExit":        &rt.uncaught.beforeExit,
		"beginPlatformTask": &rt.uncaught.beginPlatformTask,
		"endPlatformTask":   &rt.uncaught.endPlatformTask,
	} {
		if *dst, err = api.Get(name); err != nil {
			return err
		}
	}

	promiseReject, err := api.Get("promiseReject")
	if err != nil {
		return err
	}
	rt.tracksRejections = rt.context.SetPromiseRejectHandler(promiseReject)

	mainBody, err := rt.isolate.NewFunctionTemplate(func(*v8.FunctionCallbackInfo) *v8.Value {
		body := rt.mainBody
		rt.mainBody = nil
		if body != nil {
			body()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if rt.uncaught.mainBody, err = mainBody.GetFunction(rt.context); err != nil {
		return err
	}

	rt.eventLoop.setDrainedHook(rt.reportRejections)
	rt.eventLoop.setPlatformHook(rt.runPlatformTask)
	return nil
}

func (rt *Runtime) setNative(obj *v8.Value, name string, cb v8.FunctionCallback) error {
	tmpl, err := rt.isolate.NewFunctionTemplate(cb)
	if err != nil {
		return err
	}
	fn, err := tmpl.GetFunction(rt.context)
	if err != nil {
		return err
	}
	return obj.Set(name, fn)
}

// fatalFunc implements native.fatal(message, exitCode, origin, handlerThrew, thrown, hasSite,
// isError): no handler took an exception. With hasSite, the header shows where the runtime
// kept that the exception was thrown; otherwise an error nothing threw where it is known, as
// a rejection, is shown where it was made (see placeOf), as Node does. A handler's own exception gets none.
// A value that isn't an error gets its header inline, right above it.
func (rt *Runtime) fatalFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) < 4 {
		return nil
	}
	if rt.ended() {
		return nil
	}
	var thrown *v8.Value
	if len(args) > 4 {
		thrown = args[4]
	}
	uncaught := &UncaughtError{
		Message:      args[0].String(),
		ExitCode:     int(args[1].Integer()),
		Origin:       args[2].String(),
		HandlerThrew: args[3].Boolean(),
		Thrown:       thrown,
	}
	if len(args) > 6 && !uncaught.HandlerThrew {
		var place *v8.ExceptionPlace
		if args[5].Boolean() && len(rt.sites) > 0 {
			place = rt.sites[len(rt.sites)-1]
		}
		uncaught.Source = rt.sourceHeader(place)
		if uncaught.Source == "" {
			uncaught.Source = rt.sourceHeader(rt.madePlace)
		}
		uncaught.SourceInline = uncaught.Source != "" && !args[6].Boolean()
	}
	rt.madePlace = nil
	rt.fatal.Store(uncaught)
	rt.stopRunning()
	return nil
}

// Exit ends the runtime as process.exit() does once its 'exit' listeners have run: nothing
// more of the program runs, and Run returns an *ExitError with code. Later calls do nothing.
func (rt *Runtime) Exit(code int) {
	if rt.ended() {
		// The runtime has already ended, but JavaScript is running again, as when an
		// embedder calls RunScript afterwards. Stop it all the same.
		rt.isolate.TerminateExecution()
		return
	}
	rt.exited.Store(&ExitError{Code: code})
	rt.stopRunning()
}

// ended reports whether an uncaught exception or process.exit() has ended the runtime.
func (rt *Runtime) ended() bool {
	return rt.outOfMemory.Load() || rt.fatal.Load() != nil || rt.exited.Load() != nil
}

// stopRunning stops everything still queued once the runtime has ended.
func (rt *Runtime) stopRunning() {
	rt.eventLoop.CancelAllTimers()
	rt.eventLoop.ClearAllMicrotasks()
	rt.eventLoop.Stop()
	// Clearing the loop's queues does not reach V8's promise queue, which V8 runs by itself
	// as soon as the stack empties, and JavaScript that called into Go may still be on the
	// stack. Terminating stops both before they run any more of the program.
	rt.isolate.TerminateExecution()
	// Termination alone doesn't stop the queued reactions: once it has unwound to the
	// outermost call V8 clears it, and its automatic checkpoint then runs them all. A
	// checkpoint run now, with termination requested, lands the termination on the first
	// reaction before any of its body runs, and V8 then discards the whole queue. Inside a
	// reaction this does nothing, and V8 discards the rest of the queue as it unwinds.
	rt.context.PerformMicrotaskCheckpoint()
	// Whatever is still on the stack must keep unwinding.
	rt.isolate.TerminateExecution()
}

// MakeCallback calls a JavaScript function from the event loop, the way node::MakeCallback
// does. Use it for any call Go starts with no JavaScript waiting on its result: if the
// function throws, the exception goes to process.on('uncaughtException'), or else ends the
// runtime. A plain Value.Call would hand the exception to Go, where it stops existing unless
// the caller does this same work. It returns nil if the function threw, or if the runtime
// has already ended. A nil recv means the global object, as it does for Value.Call.
func (rt *Runtime) MakeCallback(fn, recv *v8.Value, args ...*v8.Value) *v8.Value {
	if rt.ended() || fn == nil || !fn.IsFunction() {
		return nil
	}
	if recv == nil {
		global, err := rt.context.Global()
		if err != nil {
			return nil
		}
		defer global.Release()
		recv = global
	}
	callArgs := make([]*v8.Value, 0, len(args)+2)
	callArgs = append(callArgs, fn, recv)
	callArgs = append(callArgs, args...)
	// The only error left is a terminated isolate, which is reported through IsKilled.
	result, _ := rt.uncaught.callback.Call(nil, callArgs...)
	if rt.ended() {
		rt.keepTerminating()
		return nil
	}
	return result
}

// keepTerminating asks for termination again. V8 consumes the request once the stack has
// unwound, and a runtime that has ended still has work in its promise queue until
// UncaughtError discards it.
func (rt *Runtime) keepTerminating() {
	rt.isolate.TerminateExecution()
}

// handleUncaught treats a value as an exception nothing caught, as if it had been thrown
// from a callback. It reports whether the runtime survived. place is where it was thrown,
// or nil.
func (rt *Runtime) handleUncaught(thrown *v8.Value, place *v8.ExceptionPlace) bool {
	if !rt.ended() {
		rt.sites = append(rt.sites, place)
		// trigger reports a handler's exception itself, so this call cannot fail with one.
		_, _ = rt.uncaught.trigger.Call(nil, thrown, rt.context.NewBoolean(false), rt.context.NewBoolean(place != nil))
		rt.sites[len(rt.sites)-1] = nil
		rt.sites = rt.sites[:len(rt.sites)-1]
	}
	if rt.ended() {
		rt.keepTerminating()
		return false
	}
	return true
}

// runScheduledTicks runs process.nextTick callbacks queued while no callback into
// JavaScript was on the stack to run them when it returned.
func (rt *Runtime) runScheduledTicks() {
	if rt.ended() {
		return
	}
	_, _ = rt.uncaught.runScheduledTicks.Call(nil)
	if rt.ended() {
		rt.keepTerminating()
	}
}

// QueueMicrotaskFunction returns the global queueMicrotask: its callback runs as a V8
// microtask, in order with promise reactions, and an exception it throws goes to
// 'uncaughtException'.
func (rt *Runtime) QueueMicrotaskFunction() *v8.Value {
	return rt.uncaught.queueMicrotask
}

// WatchModuleEvaluation gives a rejection of a module's evaluation promise to the handlers
// as soon as it happens, however long the module's open handles keep the event loop running.
func (rt *Runtime) WatchModuleEvaluation(promise *v8.Value) {
	_, _ = rt.uncaught.watchModule.Call(nil, promise)
}

// MarkPromiseHandled stops a promise counting as unhandled, for Go code that reads the
// promise's state itself.
func (rt *Runtime) MarkPromiseHandled(promise *v8.Value) {
	_, _ = rt.uncaught.markHandled.Call(nil, promise)
}

// UncaughtError returns the exception that ended this runtime, or nil. Embedders who run the
// event loop themselves rather than through Run should check it afterwards. Call it with no
// JavaScript on the stack: the first call after the runtime ends throws away the promise
// reactions still queued, which leaves the isolate readable through RunScript and GetGlobal.
func (rt *Runtime) UncaughtError() *UncaughtError {
	rt.settleEnd()
	return rt.fatal.Load()
}

// ExitError returns the process.exit() that ended this runtime, or nil. Like UncaughtError,
// call it with no JavaScript on the stack.
func (rt *Runtime) ExitError() *ExitError {
	rt.settleEnd()
	return rt.exited.Load()
}

// Ended returns what ended this runtime, an *OutOfMemoryError, an *UncaughtError or an
// *ExitError, or nil if it hasn't ended. Embedders who run the event loop themselves
// should check it afterwards.
func (rt *Runtime) Ended() error {
	if rt.outOfMemory.Load() {
		rt.settleEnd()
		return &OutOfMemoryError{}
	}
	if uncaught := rt.UncaughtError(); uncaught != nil {
		return uncaught
	}
	if exit := rt.ExitError(); exit != nil {
		return exit
	}
	return nil
}

// settleEnd throws away the promise reactions still queued once the runtime has ended.
func (rt *Runtime) settleEnd() {
	if !rt.ended() || rt.fatalSettled {
		return
	}
	rt.fatalSettled = true
	// V8 empties its queue when execution terminates during a checkpoint, and the first
	// reaction's function is where termination lands, before any of its body runs.
	rt.isolate.TerminateExecution()
	rt.context.PerformMicrotaskCheckpoint()
	if !rt.IsKilled() && !rt.outOfMemory.Load() {
		rt.isolate.CancelTerminateExecution()
	}
}

// TracksRejections reports whether this runtime's V8 glue reports promise rejections. See
// Context.SetPromiseRejectHandler.
func (rt *Runtime) TracksRejections() bool {
	return rt.tracksRejections
}

// BindProcess adds the methods only this package can implement to the process object.
func (rt *Runtime) BindProcess(process *v8.Value) error {
	_, err := rt.uncaught.bindProcess.Call(nil, process)
	return err
}

// reportRejections runs once the microtask queues are empty, which is the point where a
// promise rejected with no handler has had its chance to get one.
// runPlatformTask runs one task V8 has queued for the isolate, such as one
// FinalizationRegistry's cleanup, as a callback: its callbacks, then the
// ticks and promise jobs they queued, as Node does after each task. The loop
// calls it on its own goroutine and never inside a callback, then handles
// what the task left (rejections, ticks) as after any other callback before
// running the next. It reports whether it ran a task.
func (rt *Runtime) runPlatformTask() bool {
	if rt.ended() || rt.execController.IsDone() {
		return false
	}
	if _, err := rt.uncaught.beginPlatformTask.Call(nil); err != nil {
		return false
	}
	ran := rt.context.PumpMessageLoop()
	_, _ = rt.uncaught.endPlatformTask.Call(nil)
	if rt.ended() {
		rt.keepTerminating()
		return false
	}
	return ran
}

func (rt *Runtime) reportRejections() {
	for rt.rejectionsPending && !rt.ended() && !rt.execController.IsDone() {
		rt.rejectionsPending = false
		if _, err := rt.uncaught.processRejections.Call(nil); err != nil {
			return
		}
		// Work the listeners queued runs before the next batch, and could still handle a
		// rejection they made. The loop comes back here once it has run.
		if rt.eventLoop.hasMicrotasks() {
			return
		}
	}
}

// runMainScript runs the main script from inside a native call. V8 runs its promise queue
// when the stack empties, even if the stack is emptying because of an exception, so running
// the script directly would let queued reactions run ahead of the handlers, or instead of
// a fatal exit. It returns nil in place of an error if a handler took the exception.
func (rt *Runtime) runMainScript(source, origin string) (*v8.Value, error) {
	var result *v8.Value
	var scriptErr error
	rt.mainBody = func() {
		var err error
		if result, err = rt.RunScript(source, origin); err != nil {
			result = nil
			scriptErr = rt.reportScriptError(err)
		}
	}
	if _, err := rt.uncaught.runMain.Call(nil, rt.uncaught.mainBody); err != nil && scriptErr == nil && !rt.ended() {
		scriptErr = err
	}
	return result, scriptErr
}

// reportScriptError gives an exception from the main script to the handlers. A script can
// register a handler and then throw, and in Node it keeps running after that. It returns nil
// if a handler took the exception, and otherwise the error Run should return.
func (rt *Runtime) reportScriptError(scriptErr error) error {
	if rt.ended() {
		return rt.endedError()
	}
	if errors.Is(scriptErr, v8.ErrExecutionTerminated) || rt.IsDone() {
		return scriptErr
	}
	thrown := rt.context.TakeLastScriptException()
	place := rt.context.TakeExceptionPlace()
	if thrown == nil {
		// The V8 glue predates TakeLastScriptException, so only the text survived. Node
		// would hand over the object: its name, message and stack come through here, and
		// its other properties do not.
		text, err := rt.context.NewString(scriptErr.Error())
		if err != nil {
			return scriptErr
		}
		if thrown, err = rt.uncaught.rebuildThrown.Call(nil, text); err != nil {
			return scriptErr
		}
	}
	if rt.handleUncaught(thrown, place) {
		return nil
	}
	if rt.ended() {
		return rt.endedError()
	}
	return fmt.Errorf("uncaught: %w", scriptErr)
}

// endedError returns what ended the runtime, without settling its promise queue.
func (rt *Runtime) endedError() error {
	if rt.outOfMemory.Load() {
		return &OutOfMemoryError{}
	}
	if uncaught := rt.fatal.Load(); uncaught != nil {
		return uncaught
	}
	if exit := rt.exited.Load(); exit != nil {
		return exit
	}
	return nil
}
