package nodejs

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"proto.zip/studio/orbital/pkg/runtime"
)

// CancelOpenFetches ends the main thread's and the workers' fetches, nested ones included,
// and leaves a net socket and a timer the script keeps working.
func TestCancelOpenFetches_WorkersSocketsAndTimers(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("part"))
		if r.URL.Path == "/body" {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer web.Close()

	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		conn, err := echo.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		lines := bufio.NewScanner(conn)
		for lines.Scan() {
			_, _ = conn.Write([]byte(lines.Text() + "\n"))
		}
	}()

	inner := writeWorker(t, "inner.js", `
const { parentPort, workerData } = require('worker_threads');
fetch(workerData.url + '/body').then((r) => {
	parentPort.postMessage('open');
	parentPort.once('message', async () => {
		const old = await r.text().then((v) => 'read ' + v, (e) => e.message);
		const next = await (await fetch(workerData.url + '/')).text();
		parentPort.postMessage(old + ', then ' + next);
		parentPort.close();
	});
});
`)
	outer := writeWorker(t, "outer.js", `
const { Worker, parentPort, workerData } = require('worker_threads');
const inner = new Worker(workerData.inner, { workerData });
inner.on('message', (m) => parentPort.postMessage(m));
parentPort.once('message', () => { inner.postMessage('go'); parentPort.close(); });
`)

	inst, err := New(hostAccess(&runtime.Config{EnableTimers: true, MaxWorkers: -1, MaxOpenSockets: -1, MaxOpenFiles: -1}))
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Runtime.Dispose()
	rt := inst.Runtime
	timer := time.AfterFunc(30*time.Second, func() { rt.Kill("test timeout") })
	defer timer.Stop()

	runUntil := func(source, flag string) string {
		t.Helper()
		if _, err := rt.RunScript(source, "test.js"); err != nil {
			t.Fatal(err)
		}
		read := func() string {
			v, err := rt.RunScript(`String(globalThis.`+flag+` ?? "")`, "flag.js")
			if err != nil {
				t.Fatal(err)
			}
			return v.String()
		}
		rt.EventLoop().RunUntil(func() bool { return read() != "" })
		if err := rt.Ended(); err != nil {
			t.Fatal(err)
		}
		return read()
	}

	port := echo.Addr().(*net.TCPAddr).Port
	runUntil(`(async () => {
		const { Worker } = require('worker_threads');
		const url = `+strconv.Quote(web.URL)+`;
		globalThis.url = url;
		globalThis.ticks = 0;
		globalThis.interval = setInterval(() => { ticks++; }, 1);
		globalThis.sock = require('net').connect(`+strconv.Itoa(port)+`, '127.0.0.1');
		await new Promise((r) => sock.once('connect', r));
		globalThis.held = await fetch(url + '/body');
		globalThis.w = new Worker(`+strconv.Quote(outer)+`, { workerData: { url, inner: `+strconv.Quote(inner)+` } });
		await new Promise((r) => w.once('message', r));
		globalThis.ready = 1;
	})();`, "ready")

	if n := rt.CancelOpenFetches(); n != 2 {
		t.Errorf("CancelOpenFetches() = %d, want the main thread's and the nested worker's", n)
	}

	got := runUntil(`(async () => {
		const before = ticks;
		const own = await held.text().then((v) => 'read ' + v, (e) => e.message);
		const worker = await new Promise((r) => { w.once('message', r); w.postMessage('go'); });
		const echoed = await new Promise((r) => { sock.once('data', (d) => r(String(d).trim())); sock.write('still here\n'); });
		while (ticks === before) await new Promise((r) => setTimeout(r, 1));
		clearInterval(interval);
		sock.end();
		globalThis.got = [own, worker, echoed].join('; ');
	})();`, "got")
	want := "The fetch was cancelled; The fetch was cancelled, then part; still here"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}
