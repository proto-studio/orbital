package nodejs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"proto.zip/studio/orbital/pkg/nodejs/console"
	"proto.zip/studio/orbital/pkg/runtime"
	"proto.zip/studio/orbital/pkg/v8"
)

// recordingStream is an embedder's output stream that keeps what it's given, or fails.
type recordingStream struct {
	mu  sync.Mutex
	buf bytes.Buffer
	err error
}

func (s *recordingStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	return s.buf.Write(p)
}

func (s *recordingStream) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

const stdioTimeout = 10 * time.Second

// newStdioInstance makes a runtime from cfg as it is, with no stream filled in.
func newStdioInstance(t *testing.T, cfg *runtime.Config) *Instance {
	t.Helper()
	cfg.EnableConsole = true
	cfg.EnableTimers = true
	cfg.Timeout = stdioTimeout
	inst, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(inst.Runtime.Dispose)
	return inst
}

// hostOutput runs fn with the host's stdout and stderr captured, and returns what reached them.
func hostOutput(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	fn()
	w.Close()
	out, _ := io.ReadAll(r)
	return string(out)
}

func TestStdio_OutputReachesTheEmbeddersStreams(t *testing.T) {
	stdout, stderr := &recordingStream{}, &recordingStream{}
	host := hostOutput(t, func() {
		inst := newStdioInstance(t, &runtime.Config{Stdout: stdout, Stderr: stderr})
		got := runIn(t, inst, `
const fs = require('fs');
console.log('console');
process.stdout.write('stream\n');
fs.writeSync(1, 'writeSync\n');
fs.writevSync(1, [Buffer.from('writev'), Buffer.from('Sync\n')]);
console.error('console');
process.stderr.write('stream\n');
fs.writeSync(2, 'writeSync\n');
fs.write(1, 'write\n', () => fs.writev(1, [Buffer.from('writev\n')], () => done({
  isTTY: [process.stdin.isTTY, process.stdout.isTTY, process.stderr.isTTY],
  isatty: [0, 1, 2].map(require('tty').isatty),
})));
`)
		no := []any{false, false, false}
		wantJSON(t, got, map[string]any{"isTTY": no, "isatty": no})
	})
	if want := "console\nstream\nwriteSync\nwritevSync\nwrite\nwritev\n"; stdout.String() != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
	if want := "console\nstream\nwriteSync\n"; stderr.String() != want {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
	if host != "" {
		t.Errorf("the host's streams got %q", host)
	}
}

func TestStdio_UnsetStreamsAreClosed(t *testing.T) {
	host := hostOutput(t, func() {
		inst := newStdioInstance(t, &runtime.Config{ProcessSpawner: runtime.NewRealProcessSpawner()})
		got := runIn(t, inst, `
const fs = require('fs');
const events = [];
const info = (e) => e && [e.code, e.syscall, e.message];
const thrown = (fn) => { try { fn(); return null; } catch (e) { return info(e); } };
console.log('dropped');
console.error('dropped');
process.emitWarning('dropped');
process.emitWarning('dropped too');
const sync = [
  thrown(() => fs.writeSync(1, 'x')), thrown(() => fs.writevSync(2, [Buffer.from('x')])),
  thrown(() => fs.readSync(0, Buffer.alloc(1))), thrown(() => fs.readSync(0, Buffer.alloc(1), 0, 1, 0)),
];
const spawned = thrown(() => { throw require('child_process').spawnSync('true', { stdio: 'inherit' }).error; });
process.stdout.on('error', (e) => events.push(['error', ...info(e)]));
const returned = process.stdout.write('x', (e) => events.push(['callback', e.code]));
process.stdin.on('error', (e) => {
  fs.write(1, 'x', (w) => fs.read(0, Buffer.alloc(1), 0, 1, null, (r) => done({
    sync, spawned: spawned[0], returned, events, stdin: info(e), async: [info(w), info(r)],
  })));
});
process.stdin.resume();
`)
		write := []any{"EPERM", "write", "EPERM: operation not permitted, write"}
		read := []any{"EPERM", "read", "EPERM: operation not permitted, read"}
		wantJSON(t, got, map[string]any{
			"sync":     []any{write, write, read, read},
			"spawned":  "EPERM",
			"returned": false,
			"events":   []any{[]any{"callback", "EPERM"}, []any{"error", "EPERM", "write", "write EPERM"}},
			"stdin":    []any{"EPERM", "read", "read EPERM"},
			"async":    []any{write, read},
		})
	})
	if host != "" {
		t.Errorf("the host's streams got %q", host)
	}
}

// As in Node, a failed write nothing listens for is an uncaught exception.
func TestStdio_UnhandledWriteErrorIsUncaught(t *testing.T) {
	inst := newStdioInstance(t, &runtime.Config{Stdout: &recordingStream{err: errors.New("no errno")}})
	_, err := inst.Runtime.Run(`process.stdout.write('x')`, "test.js")
	var uncaught *runtime.UncaughtError
	if !errors.As(err, &uncaught) || !strings.Contains(err.Error(), "write EIO") {
		t.Errorf("Run returned %v, want an uncaught write EIO", err)
	}
}

func TestStdio_StdinReads(t *testing.T) {
	for name, test := range map[string]struct{ script, want string }{
		"events":   {`let s = ''; process.stdin.on('data', (d) => { s += d; }).on('end', () => done({ s }));`, "in\x00put"},
		"iterator": {`(async () => { let s = ''; for await (const d of process.stdin) s += d; done({ s }); })();`, "in\x00put"},
		"readSync": {`const b = Buffer.alloc(9), fs = require('fs'); let n = fs.readSync(0, b); n += fs.readSync(0, b, n); done({ s: b.toString('latin1', 0, n) });`, "in\x00put"},
		"position": {`const b = Buffer.alloc(3); require('fs').readSync(0, b, 0, 3, 3); done({ s: String(b) });`, "put"},
		"read":     {`const b = Buffer.alloc(9); require('fs').read(0, b, 0, 9, null, (e, n) => done({ s: b.toString('latin1', 0, n) }));`, "in\x00put"},
		"readv":    {`const a = Buffer.alloc(2), b = Buffer.alloc(4); require('fs').readvSync(0, [a, b]); done({ s: a + String(b) });`, "in\x00put"},
	} {
		t.Run(name, func(t *testing.T) {
			inst := newStdioInstance(t, &runtime.Config{Stdin: strings.NewReader("in\x00put")})
			wantJSON(t, runIn(t, inst, test.script), map[string]any{"s": test.want})
		})
	}
}

// runToEnd runs a script that has to end by itself. Run returns no error at Config.Timeout, so
// the time it took tells a script that ended from one that was stopped.
func runToEnd(t *testing.T, inst *Instance, script string) {
	t.Helper()
	start := time.Now()
	if _, err := inst.Runtime.Run(script, "test.js"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > stdioTimeout/2 {
		t.Fatalf("the program was still running after %v", took)
	}
}

// As in Node, stdin keeps the program running only while it's reading: not when a script just
// looks at it, pauses it, unrefs it or destroys it. What arrives while it's paused isn't lost.
func TestStdio_WaitingStdinDoesNotHoldTheProgram(t *testing.T) {
	for name, script := range map[string]string{
		"touched":   `process.stdin.isTTY;`,
		"paused":    `process.stdin.on('data', () => {}); setTimeout(() => process.stdin.pause(), 20);`,
		"unref":     `process.stdin.on('data', () => {}); process.stdin.unref();`,
		"destroyed": `process.stdin.on('data', () => {}); setTimeout(() => process.stdin.destroy(), 20);`,
	} {
		t.Run(name, func(t *testing.T) {
			r, w := io.Pipe()
			defer w.Close()
			inst := newStdioInstance(t, &runtime.Config{Stdin: r})
			runToEnd(t, inst, script)
		})
	}

	// Other work keeps this one running when the input arrives, which must not start stdin
	// reading again.
	t.Run("paused with input", func(t *testing.T) {
		r, w := io.Pipe()
		defer w.Close()
		go func() {
			time.Sleep(60 * time.Millisecond)
			io.WriteString(w, "late")
		}()
		inst := newStdioInstance(t, &runtime.Config{Stdin: r})
		runToEnd(t, inst, `
process.stdin.on('data', () => {});
setTimeout(() => process.stdin.pause(), 20);
setTimeout(() => {}, 150);
`)
	})

	r, w := io.Pipe()
	inst := newStdioInstance(t, &runtime.Config{Stdin: r})
	feed, err := inst.Runtime.Isolate().NewFunctionTemplate(func(*v8.FunctionCallbackInfo) *v8.Value {
		go func() { io.WriteString(w, "late"); w.Close() }()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := feed.GetFunction(inst.Runtime.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.Runtime.SetGlobal("feed", fn); err != nil {
		t.Fatal(err)
	}
	got := runIn(t, inst, `
let s = '';
process.stdin.on('data', (d) => { s += d; }).on('end', () => done({ s }));
setTimeout(() => { process.stdin.pause(); feed(); }, 20);
setTimeout(() => process.stdin.resume(), 60);
`)
	wantJSON(t, got, map[string]any{"s": "late"})
}

// A child inherits a stream that is a file. One without a descriptor can't be passed on, and
// the host's isn't used in its place.
func TestStdio_ChildInheritsOnlyFiles(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	host := hostOutput(t, func() {
		inst := newStdioInstance(t, &runtime.Config{
			ProcessSpawner: runtime.NewRealProcessSpawner(), Stdout: w, Stderr: &recordingStream{},
		})
		got := runIn(t, inst, `
const run = (stdio) => { const { status, error } = require('child_process').spawnSync('echo', ['hi'], { stdio }); return error ? error.code : status; };
done({ file: run(['ignore', 'inherit', 'ignore']), writer: run(['ignore', 'ignore', 'inherit']) });
`)
		wantJSON(t, got, map[string]any{"file": 0.0, "writer": "EBADF"})
	})
	w.Close()
	if out, _ := io.ReadAll(r); string(out) != "hi\n" {
		t.Errorf("the child wrote %q", out)
	}
	if host != "" {
		t.Errorf("the host's streams got %q", host)
	}
}

// A console with a writer of its own uses it rather than Config.Stdout, until it's removed.
func TestStdio_ConsoleWriterTakesPrecedence(t *testing.T) {
	stdout, writer := &recordingStream{}, runtime.NewBufferedWriter()
	inst := newStdioInstance(t, &runtime.Config{Stdout: stdout})
	mod, _ := inst.Runtime.GetModule("console")
	for _, w := range []runtime.Writer{writer, nil} {
		mod.(*console.Console).SetWriter(w)
		if _, err := inst.Runtime.Run(`console.log('one')`, "test.js"); err != nil {
			t.Fatal(err)
		}
	}
	if len(writer.LogMessages) != 1 || stdout.String() != "one\n" {
		t.Errorf("writer got %q, stdout got %q", writer.LogMessages, stdout)
	}
}

// A console without a formatter of its own uses the default one everywhere, including for an
// error whose cause can't be read.
func TestStdio_DefaultFormatterPrintsUnreadableProperty(t *testing.T) {
	stdout := &recordingStream{}
	inst := newStdioInstance(t, &runtime.Config{Stdout: stdout})
	if _, err := inst.Runtime.Run(`
const e = new Error('boom');
Object.defineProperty(e, 'cause', { get() { throw new Error('unreadable'); } });
console.log(e);
`, "test.js"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "Error: boom") || !strings.Contains(stdout.String(), "[cause]: undefined") {
		t.Errorf("stdout = %q", stdout)
	}
}

// streamWriter is a console writer that marks what it's given and writes it to a stream.
type streamWriter struct {
	mark string
	out  *recordingStream
}

func (w streamWriter) Log(m string)   { io.WriteString(w.out, w.mark+m+"\n") }
func (w streamWriter) Warn(m string)  { w.Log(m) }
func (w streamWriter) Error(m string) { w.Log(m) }
func (w streamWriter) Clear()         {}

// markFormatter marks every value it formats.
type markFormatter struct{ runtime.PlainFormatter }

func (*markFormatter) FormatValue(value any, _ runtime.ValueType) string {
	return fmt.Sprintf("<%v>", value)
}

// realmsScript prints from the main runtime, a worker, a worker's worker and a loader realm.
const realmsScript = `
const { Worker } = require('worker_threads');
const print = (name) => "console.log('" + name + "', 1); process.stdout.write('" + name + " stream\\n', () => {}); process.stdout.on('error', () => {});";
(0, eval)(print('main'));
require('fs').writeFileSync('/loader.mjs', print('loader'));
require('module').register('file:///loader.mjs');
const nested = "new (require('worker_threads').Worker)(" + JSON.stringify(print('nested')) + ", { eval: true });";
new Worker(print('worker') + nested, { eval: true }).on('exit', () => done({}));
`

func TestStdio_WorkersInherit(t *testing.T) {
	console1 := []string{"loader 1", "main 1", "nested 1", "worker 1"}
	marked := []string{"w:loader <1>", "w:main <1>", "w:nested <1>", "w:worker <1>"}
	streams := []string{"loader stream", "main stream", "nested stream", "worker stream"}
	for name, test := range map[string]struct {
		stdout, writer bool
		want           []string
	}{
		"streams":            {stdout: true, want: append(append([]string{}, console1...), streams...)},
		"writer":             {writer: true, want: marked},
		"streams and writer": {stdout: true, writer: true, want: append(append([]string{}, streams...), marked...)},
		"closed":             {},
	} {
		t.Run(name, func(t *testing.T) {
			out := &recordingStream{}
			host := hostOutput(t, func() {
				cfg := &runtime.Config{MaxWorkers: -1, MaxOpenFiles: -1, Filesystem: runtime.NewMemoryFilesystem()}
				if test.stdout {
					cfg.Stdout = out
				}
				inst := newStdioInstance(t, cfg)
				if test.writer {
					mod, _ := inst.Runtime.GetModule("console")
					mod.(*console.Console).SetWriter(streamWriter{"w:", out})
					mod.(*console.Console).SetFormatter(&markFormatter{})
				}
				runIn(t, inst, realmsScript)
			})
			got := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			if out.String() == "" {
				got = nil
			}
			slices.Sort(got)
			slices.Sort(test.want)
			if !slices.Equal(got, test.want) {
				t.Errorf("got %q, want %q", got, test.want)
			}
			if host != "" {
				t.Errorf("the host's streams got %q", host)
			}
		})
	}
}

// A stream the parent doesn't have fails in its workers with the same error.
func TestStdio_UnsetStreamsAreClosedInWorkers(t *testing.T) {
	inst := newStdioInstance(t, &runtime.Config{MaxWorkers: 1})
	got := runIn(t, inst, `
new (require('worker_threads').Worker)(`+"`"+`
const fs = require('fs');
const code = (fn) => { try { fn(); return null; } catch (e) { return e.code; } };
require('worker_threads').parentPort.postMessage({
  read: code(() => fs.readSync(0, Buffer.alloc(1))), write: code(() => fs.writeSync(1, 'x')),
});
`+"`"+`, { eval: true }).on('message', done);
`)
	wantJSON(t, got, map[string]any{"read": "EPERM", "write": "EPERM"})
}

// A writer set while a worker runs applies to that worker.
func TestStdio_RunningWorkerUsesALaterWriter(t *testing.T) {
	first, second := &recordingStream{}, &recordingStream{}
	inst := newStdioInstance(t, &runtime.Config{MaxWorkers: 1})
	mod, _ := inst.Runtime.GetModule("console")
	con := mod.(*console.Console)
	con.SetWriter(streamWriter{"", first})
	swap, err := inst.Runtime.Isolate().NewFunctionTemplate(func(*v8.FunctionCallbackInfo) *v8.Value {
		con.SetWriter(streamWriter{"", second})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := swap.GetFunction(inst.Runtime.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.Runtime.SetGlobal("swap", fn); err != nil {
		t.Fatal(err)
	}
	runIn(t, inst, `
const w = new (require('worker_threads').Worker)(`+"`"+`
const { parentPort } = require('worker_threads');
console.log('before');
parentPort.on('message', () => { console.log('after'); parentPort.close(); process.exit(); });
parentPort.postMessage('ready');
`+"`"+`, { eval: true });
w.on('message', () => { swap(); w.postMessage('go'); }).on('exit', () => done({}));
`)
	if first.String() != "before\n" || second.String() != "after\n" {
		t.Errorf("first writer got %q, second got %q", first, second)
	}
}
