package nodejs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	goruntime "runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"proto.zip/studio/orbital/pkg/runtime"
	"proto.zip/studio/orbital/pkg/v8"
)

const loopStopChildEnv = "ORBITAL_LOOP_STOP_CHILD"

// loopStopCase is one loop, and how it's meant to end. It runs in a process of its own: a
// loop that can't be stopped holds its thread for good, or takes gigabytes and has V8 abort.
type loopStopCase struct {
	Script string
	// Stop is what ends it: "kill" (Runtime.Kill, or terminate() for a worker), "timeout"
	// (Config.Timeout), "dispose"
	// (a worker whose parent runtime is killed and disposed), or "memory" (a 128 MB limit).
	Stop   string
	Worker bool
	// Unchecked runs it with AllowUnstoppableLoops.
	Unchecked bool
}

const (
	// ringLoop holds on to a fixed amount of memory, so only a kill ends it.
	ringLoop = `const a = []; for (let i = 0; ; i++) a[i % 100] = new Array(1000).fill(1.5);`
	// growLoop holds on to everything it allocates.
	growLoop = `const a = []; for (;;) a.push(new Array(1000).fill(1.5));`
	// boundedLoop would end by itself, holding about 1 GB.
	boundedLoop = `const a = []; for (let i = 0; i < 131072; i++) a.push(new Array(1000).fill(1.5));`
	// The hot loops are in functions V8 has already optimized when they're asked to run for good.
	hotRingLoop = `const a = [];
function f(n) { for (let i = 0; i < n; i++) a[i % 100] = new Array(1000).fill(1.5); }
for (let i = 0; i < 20000; i++) f(10);
f(Infinity);`
	hotGrowLoop = `let a = [];
function f(n) { for (let i = 0; i < n; i++) a.push(new Array(1000).fill(1.5)); }
for (let i = 0; i < 20000; i++) { f(10); a = []; }
f(Infinity);`
)

// A loop whose body allocates arrays stops for Runtime.Kill and for the memory limit, on the
// main thread and in a worker, however it came to be optimized.
func TestAllocatingLoopsStop(t *testing.T) {
	if spec := os.Getenv(loopStopChildEnv); spec != "" {
		runLoopStopChild(t, spec)
		return
	}
	loops := []struct{ name, script, stop string }{
		{"ring", ringLoop, "kill"},
		{"hot ring", hotRingLoop, "kill"},
		{"ring", ringLoop, "timeout"},
		{"ring", ringLoop, "dispose"},
		{"hot ring", hotRingLoop, "dispose"},
		{"grow", growLoop, "memory"},
		{"bounded", boundedLoop, "memory"},
		{"hot grow", hotGrowLoop, "memory"},
	}
	for _, loop := range loops {
		for _, worker := range []bool{false, true} {
			if loop.stop == "dispose" && !worker || loop.stop == "timeout" && worker {
				continue
			}
			where := "main"
			if worker {
				where = "worker"
			}
			t.Run(loop.name+"/"+loop.stop+"/"+where, func(t *testing.T) {
				t.Parallel()
				out, err := loopStopChild(t, "TestAllocatingLoopsStop", loopStopCase{Script: loop.script, Stop: loop.stop, Worker: worker})
				if err != nil {
					t.Fatalf("the loop didn't stop: %v\n%s", err, out)
				}
			})
		}
	}
}

// AllowUnstoppableLoops really turns V8's optimization back on, which shows as a loop that a
// kill can't stop. When a V8 update fixes that, this fails, and the setting can go.
func TestAllowUnstoppableLoopsTakesEffect(t *testing.T) {
	if spec := os.Getenv(loopStopChildEnv); spec != "" {
		runLoopStopChild(t, spec)
		return
	}
	out, err := loopStopChild(t, "TestAllowUnstoppableLoopsTakesEffect", loopStopCase{Script: ringLoop, Stop: "kill", Unchecked: true})
	if err == nil || !strings.Contains(string(out), "still running") {
		t.Fatalf("child = %v, want the loop still running after a kill\n%s", err, out)
	}
}

// loopStopChild runs c in a process of its own, for at most a minute.
func loopStopChild(t *testing.T, test string, c loopStopCase) ([]byte, error) {
	t.Helper()
	spec, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+test+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), loopStopChildEnv+"="+string(spec))
	return cmd.CombinedOutput()
}

// giveUp ends the child process whatever its other threads are doing.
func giveUp(why string) {
	fmt.Println(why)
	os.Exit(3)
}

func runLoopStopChild(t *testing.T, spec string) {
	var c loopStopCase
	if err := json.Unmarshal([]byte(spec), &c); err != nil {
		t.Fatal(err)
	}
	if c.Unchecked {
		if err := v8.AllowUnstoppableLoops(); err != nil {
			t.Fatal(err)
		}
	}
	go func() {
		for range time.Tick(20 * time.Millisecond) {
			if used := peakMemory(); used > 700*mib {
				giveUp(fmt.Sprintf("used %d MB with a limit of 128 MB", used/mib))
			}
		}
	}()

	// A worker's heap has the same 128 MB as the main one, so with a worker the budget they
	// share has room for both.
	budget := runtime.NewMemoryBudget(128 * mib)
	if c.Worker {
		budget = runtime.NewMemoryBudget(256 * mib)
	}
	inst := newBudgeted(t, budget, 128*mib)
	if c.Stop == "timeout" {
		timed, err := New(&runtime.Config{Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		inst = timed
	}
	script := c.Script
	if c.Worker {
		script = fmt.Sprintf(`
const { Worker } = require('worker_threads');
const w = new Worker(%q, { eval: true });
let error;
w.on('error', (e) => { error = e.code; });
w.on('exit', () => { globalThis.ended = error || 'stopped'; });
if (%t) w.on('online', () => setTimeout(() => w.terminate(), 1000));
`, c.Script, c.Stop == "kill")
	}

	// The optimized code is in place well within a second.
	const running = time.Second
	const patience = 5 * time.Second
	if c.Stop == "dispose" || c.Stop == "kill" && !c.Worker {
		time.AfterFunc(running, func() { inst.Runtime.Kill("test") })
	}
	timeout := 30 * time.Second
	if c.Stop != "memory" {
		timeout = running + patience
	}
	watchdog := time.AfterFunc(timeout, func() { giveUp("still running") })
	defer watchdog.Stop()

	_, err := inst.Runtime.Run(script, "loop.js")
	switch {
	case c.Stop == "dispose":
		// The worker's heap is given back to the budget once the worker has stopped.
		inst.Runtime.Dispose()
		for budget.Used() > 0 {
			time.Sleep(10 * time.Millisecond)
		}
	case c.Worker:
		ended, globalErr := inst.Runtime.GetGlobal("ended")
		if err != nil || globalErr != nil {
			t.Fatalf("Run = %v, reading the result = %v", err, globalErr)
		}
		want := "stopped"
		if c.Stop == "memory" {
			want = "ERR_WORKER_OUT_OF_MEMORY"
		}
		if got := ended.String(); got != want {
			t.Fatalf("the worker ended with %s, want %s", got, want)
		}
	case c.Stop == "memory":
		if !errors.Is(err, runtime.ErrOutOfMemory) {
			t.Fatalf("Run = %v, want out of memory", err)
		}
	case !inst.Runtime.IsKilled():
		t.Fatalf("Run = %v before the kill", err)
	}
}

// peakMemory is the most memory in bytes the process has had resident.
func peakMemory() int64 {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return 0
	}
	if goruntime.GOOS == "darwin" {
		return int64(usage.Maxrss)
	}
	return int64(usage.Maxrss) * 1024
}
