package fetch

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"proto.zip/studio/orbital/pkg/runtime"
)

// holdingClient answers by path: /headers never sends any, /body sends "part" and then
// nothing more, and anything else sends "whole" and ends. Closing a body or cancelling the
// request unblocks it, as net/http's does.
type holdingClient struct {
	// reading gets one value each time a read is about to block in Go.
	reading chan struct{}
	// waiting gets one value each time a request is waiting for headers.
	waiting chan struct{}
	closed  atomic.Int64
}

func newHoldingClient() *holdingClient {
	return &holdingClient{reading: make(chan struct{}, 4096), waiting: make(chan struct{}, 4096)}
}

func (c *holdingClient) Do(ctx context.Context, req *runtime.Request) (*runtime.Response, error) {
	resp := &runtime.Response{StatusCode: http.StatusOK}
	switch {
	case strings.HasSuffix(req.URL, "/headers"):
		c.waiting <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	case strings.HasSuffix(req.URL, "/body"):
		resp.BodyReader = &heldBody{client: c, data: strings.NewReader("part"), stop: make(chan struct{})}
	default:
		resp.BodyReader = io.NopCloser(strings.NewReader("whole"))
	}
	return resp, nil
}

func (c *holdingClient) Get(ctx context.Context, url string) (*runtime.Response, error) {
	return c.Do(ctx, &runtime.Request{Method: http.MethodGet, URL: url})
}

func (c *holdingClient) Post(ctx context.Context, url string, contentType string, body []byte) (*runtime.Response, error) {
	return c.Do(ctx, &runtime.Request{Method: http.MethodPost, URL: url, Body: body})
}

type heldBody struct {
	client *holdingClient
	data   *strings.Reader
	stop   chan struct{}
	once   sync.Once
}

func (b *heldBody) Read(p []byte) (int, error) {
	if b.data.Len() > 0 {
		return b.data.Read(p)
	}
	b.client.reading <- struct{}{}
	<-b.stop
	// A clean end is the worst case: nothing but the cancellation says it was cut off.
	return 0, io.EOF
}

func (b *heldBody) Close() error {
	b.once.Do(func() {
		b.client.closed.Add(1)
		close(b.stop)
	})
	return nil
}

// runUntilSet runs source, then the event loop until the global named flag is set.
func runUntilSet(t *testing.T, rt *runtime.Runtime, source, flag string) string {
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
	timer := time.AfterFunc(8*time.Second, func() { rt.Kill("test timeout") })
	defer timer.Stop()
	rt.EventLoop().RunUntil(func() bool { return read() != "" })
	if err := rt.Ended(); err != nil {
		t.Fatal(err)
	}
	return read()
}

func openSocketCount(t *testing.T, rt *runtime.Runtime, limit int) int {
	t.Helper()
	var releases []func()
	for range limit {
		release, err := rt.OpenSocket()
		if err != nil {
			break
		}
		releases = append(releases, release)
	}
	for _, release := range releases {
		release()
	}
	return limit - len(releases)
}

const describeOutcome = `
globalThis.outcome = (p) => p.then((v) => 'resolved ' + v,
	(e) => e.name + ': ' + e.message + (e.cause ? ': ' + e.cause.message : ''));
`

// The issue's case: responses nobody reads fill the cap, and cancelling them empties it.
func TestCancelOpenFetches_FreesUnreadResponses(t *testing.T) {
	const limit = 64
	client := newHoldingClient()
	rt := setupStreamingRuntime(t, &runtime.Config{HTTPClient: client, MaxOpenSockets: limit})
	defer rt.Dispose()

	for run := range 3 {
		got := runUntilSet(t, rt, describeOutcome+`globalThis.full = undefined;
			(async () => {
				for (let i = 0; i < 64; i++) await fetch("http://example.test/body");
				globalThis.full = await outcome(fetch("http://example.test/"));
			})();`, "full")
		if !strings.Contains(got, "EMFILE") {
			t.Fatalf("run %d: fetch over the cap = %q, want EMFILE", run, got)
		}
		if n := rt.CancelOpenFetches(); n != limit {
			t.Fatalf("run %d: CancelOpenFetches() = %d, want %d", run, n, limit)
		}
		if n := openSocketCount(t, rt, limit); n != 0 {
			t.Fatalf("run %d: %d sockets still counted as open", run, n)
		}
		if n := rt.CancelOpenFetches(); n != 0 {
			t.Fatalf("run %d: a second CancelOpenFetches() = %d, want 0", run, n)
		}
	}
	if n := client.closed.Load(); n != 3*limit {
		t.Errorf("%d bodies closed, want %d", n, 3*limit)
	}
	// Nothing holds the event loop any more, so Run returns.
	if got := runJS(t, rt, `fetch("http://example.test/").then((r) => r.text())`); got != "whole" {
		t.Errorf("a fetch afterwards read %q", got)
	}
}

// A cancelled fetch must never look like a response that ended, whatever it was doing.
func TestCancelOpenFetches_Rejects(t *testing.T) {
	const cancelled = "TypeError: The fetch was cancelled"
	const url = `"http://example.test/body"`
	for name, tc := range map[string]struct {
		before  string // sets globalThis.ready
		waitFor func(*holdingClient) chan struct{}
		after   string // an expression, evaluated once cancelled
		want    string
	}{
		"waiting for headers": {
			before:  `globalThis.p = outcome(fetch("http://example.test/headers")); globalThis.ready = 1;`,
			waitFor: func(c *holdingClient) chan struct{} { return c.waiting },
			after:   `p`,
			want:    "TypeError: fetch failed: The fetch was cancelled",
		},
		"unread, read later with text()": {
			before: `fetch(` + url + `).then((r) => { globalThis.r = r; globalThis.ready = 1; });`,
			after:  `outcome(r.text())`,
			want:   cancelled,
		},
		"unread, read later with a reader": {
			before: `fetch(` + url + `).then((r) => { globalThis.r = r; globalThis.ready = 1; });`,
			after: `outcome((async () => {
				const reader = r.body.getReader();
				while (!(await reader.read()).done);
			})())`,
			want: cancelled,
		},
		"partly read": {
			before: `fetch(` + url + `).then(async (r) => {
				globalThis.reader = r.body.getReader();
				globalThis.ready = new TextDecoder().decode((await reader.read()).value);
			});`,
			after: `outcome((async () => { while (!(await reader.read()).done); })())`,
			want:  cancelled,
		},
		"blocked in a read": {
			before: `fetch(` + url + `).then((r) => {
				globalThis.p = outcome(r.text()); globalThis.ready = 1;
			});`,
			waitFor: func(c *holdingClient) chan struct{} { return c.reading },
			after:   `p`,
			want:    cancelled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := newHoldingClient()
			rt := setupStreamingRuntime(t, &runtime.Config{HTTPClient: client, MaxOpenSockets: 4})
			defer rt.Dispose()

			if tc.waitFor != nil {
				// Go is blocked in the client by now, off the JavaScript thread.
				count := make(chan int, 1)
				go func() {
					<-tc.waitFor(client)
					count <- rt.CancelOpenFetches()
				}()
				got := runUntilSet(t, rt, describeOutcome+tc.before+
					`const poll = setInterval(() => {
						if (!globalThis.p) return;
						clearInterval(poll);
						p.then((v) => { globalThis.got = v; });
					}, 1);`, "got")
				if got != tc.want {
					t.Errorf("got %q, want %q", got, tc.want)
				}
				if n := <-count; n != 1 {
					t.Errorf("CancelOpenFetches() = %d, want 1", n)
				}
			} else {
				runUntilSet(t, rt, describeOutcome+tc.before, "ready")
				if n := rt.CancelOpenFetches(); n != 1 {
					t.Errorf("CancelOpenFetches() = %d, want 1", n)
				}
				got := runUntilSet(t, rt, tc.after+`.then((v) => { globalThis.got = v; });`, "got")
				if got != tc.want {
					t.Errorf("got %q, want %q", got, tc.want)
				}
			}
			if n := openSocketCount(t, rt, 4); n != 0 {
				t.Errorf("%d sockets still counted as open", n)
			}
			if got := runJS(t, rt, `fetch("http://example.test/").then((r) => r.text())`); got != "whole" {
				t.Errorf("a fetch afterwards read %q", got)
			}
		})
	}
}

// A response read to the end, cancelled or aborted by the script is already closed.
func TestCancelOpenFetches_LeavesFinishedOnes(t *testing.T) {
	rt := setupStreamingRuntime(t, &runtime.Config{HTTPClient: newHoldingClient(), MaxOpenSockets: 4})
	defer rt.Dispose()
	got := runUntilSet(t, rt, describeOutcome+`(async () => {
		const text = await (await fetch("http://example.test/")).text();
		await (await fetch("http://example.test/body")).body.cancel();
		const c = new AbortController();
		const aborted = await fetch("http://example.test/body", { signal: c.signal });
		c.abort();
		globalThis.done = text + ', ' + await outcome(aborted.text());
	})();`, "done")
	if !strings.HasPrefix(got, "whole, AbortError") {
		t.Fatalf("before cancelling: %q", got)
	}
	if n := rt.CancelOpenFetches(); n != 0 {
		t.Errorf("CancelOpenFetches() = %d, want 0", n)
	}
}

// Cancelling from other goroutines while a script starts and reads fetches: every one
// settles, nothing stays counted, and each is counted once at most.
func TestCancelOpenFetches_WhileAScriptRuns(t *testing.T) {
	const fetches = 200
	rt := setupStreamingRuntime(t, &runtime.Config{HTTPClient: newHoldingClient(), MaxOpenSockets: -1})
	defer rt.Dispose()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var count atomic.Int64
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					count.Add(int64(rt.CancelOpenFetches()))
				}
			}
		}()
	}
	got := runJS(t, rt, describeOutcome+`(async () => {
		const paths = ['body', 'headers'];
		const all = [];
		for (let i = 0; i < 200; i++) {
			all.push(outcome(fetch("http://example.test/" + paths[i % 2]).then((r) => r.text())));
			if (i % 10 === 0) await new Promise((r) => setTimeout(r, 0));
		}
		const results = await Promise.all(all);
		return results.filter((r) => !r.includes('The fetch was cancelled')).join();
	})()`)
	close(stop)
	wg.Wait()
	if got != "" {
		t.Errorf("not cancelled: %s", got)
	}
	if n := count.Load(); n != fetches {
		t.Errorf("counted %d cancelled, want %d", n, fetches)
	}
}
