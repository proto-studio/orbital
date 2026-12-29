package process

import (
	_ "embed"
	"encoding/base64"
	"io"

	goruntime "proto.zip/studio/orbital/pkg/runtime"
	"proto.zip/studio/orbital/pkg/v8"
)

//go:embed stdin.js
var stdinJS string

// maxStdinRead is the most one read asks for, whatever size the script's stream wants, as
// libuv reads a stream 64 KiB at a time.
const maxStdinRead = 64 << 10

// stdinReader reads the runtime's stdin for process.stdin. Its fields are only used on the
// JavaScript thread.
type stdinReader struct {
	rt      *goruntime.Runtime
	reading bool // a read is under way
	held    bool // that read keeps the event loop running
}

// defineStdin adds process.stdin (stdin.js).
func (p *Process) defineStdin(rt *goruntime.Runtime) error {
	r := &stdinReader{rt: rt}
	ctx := rt.Context()
	native, err := ctx.NewObject()
	if err != nil {
		return err
	}
	for name, cb := range map[string]v8.FunctionCallback{"read": r.readFunc, "hold": r.holdFunc} {
		tmpl, err := rt.Isolate().NewFunctionTemplate(cb)
		if err != nil {
			return err
		}
		fn, err := tmpl.GetFunction(ctx)
		if err != nil {
			return err
		}
		if err := native.Set(name, fn); err != nil {
			return err
		}
	}
	define, err := rt.RunScript(stdinJS, "node:internal/process/stdin")
	if err != nil {
		return err
	}
	_, err = define.Call(nil, native, ctx.NewBoolean(goruntime.IsTerminal(rt.Stdin())))
	return err
}

// hold sets whether the read under way, if any, keeps the event loop running.
func (r *stdinReader) hold(held bool) {
	held = held && r.reading
	if held == r.held {
		return
	}
	r.held = held
	if held {
		r.rt.EventLoop().AddPendingWork()
	} else {
		r.rt.EventLoop().DonePendingWork()
	}
}

// holdFunc backs hold(held).
func (r *stdinReader) holdFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	if args := info.Args(); len(args) > 0 {
		r.hold(args[0].Boolean())
	}
	return nil
}

// readFunc backs read(size, callback). A Reader can't be interrupted, so a read that a paused
// or destroyed stdin no longer wants goes on, and the next one asked for is that one.
func (r *stdinReader) readFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) < 2 || !args[1].IsFunction() || r.reading {
		return nil
	}
	r.reading = true
	size, callback := min(max(args[0].Integer(), 1), maxStdinRead), args[1]
	loop, stdin := r.rt.EventLoop(), r.rt.Stdin()
	go func() {
		buf := make([]byte, size)
		// A Reader may return no bytes and no error, which isn't the end of the input.
		n, err := io.ReadAtLeast(stdin, buf, 1)
		loop.EnqueueMicrotask(func() {
			r.hold(false)
			r.reading = false
			ctx := r.rt.Context()
			if n == 0 && err != io.EOF {
				r.rt.MakeCallback(callback, nil, errnoResult(ctx, err))
				return
			}
			data, _ := ctx.NewString(base64.StdEncoding.EncodeToString(buf[:n]))
			r.rt.MakeCallback(callback, nil, ctx.Null(), data)
		})
	}()
	return nil
}
