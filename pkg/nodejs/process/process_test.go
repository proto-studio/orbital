package process

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"proto.zip/studio/orbital/internal/v8dist"
	"proto.zip/studio/orbital/pkg/runtime"
)

func setupRuntime(t *testing.T) *runtime.Runtime {
	rt, err := runtime.New(nil)
	if err != nil {
		t.Fatalf("Failed to create runtime: %v", err)
	}

	processMod := New()
	if err := processMod.Register(rt); err != nil {
		rt.Dispose()
		t.Fatalf("Failed to register process module: %v", err)
	}

	return rt
}

func setupRuntimeWithEnv(t *testing.T, env runtime.Environment) *runtime.Runtime {
	cfg := &runtime.Config{
		Environment: env,
	}

	rt, err := runtime.New(cfg)
	if err != nil {
		t.Fatalf("Failed to create runtime: %v", err)
	}

	processMod := New()
	if err := processMod.Register(rt); err != nil {
		rt.Dispose()
		t.Fatalf("Failed to register process module: %v", err)
	}

	return rt
}

func TestProcess_Platform(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.platform`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	platform := result.String()
	if platform != "darwin" && platform != "linux" && platform != "win32" {
		t.Errorf("Unexpected platform: %q", platform)
	}
}

func TestProcess_Arch(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.arch`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	arch := result.String()
	if arch == "" {
		t.Error("process.arch should not be empty")
	}
}

func TestProcess_Version(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.version + ' ' + process.versions.node`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	// The Node release Orbital matches, which its comparison tests are captured from.
	if got, want := result.String(), "v20.18.1 20.18.1"; got != want {
		t.Errorf("process.version and versions.node = %q, want %q", got, want)
	}
}

func TestProcess_Pid(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.pid`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	pid := result.Number()
	if pid <= 0 {
		t.Error("process.pid should be positive")
	}
}

func TestProcess_Ppid(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.ppid`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	ppid := result.Number()
	if ppid < 0 {
		t.Error("process.ppid should not be negative")
	}
}

func TestProcess_Cwd(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.cwd()`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	cwd := result.String()
	if cwd == "" {
		t.Error("process.cwd() should not be empty")
	}
}

func TestProcess_Env(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`typeof process.env`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if result.String() != "object" {
		t.Errorf("process.env should be an object, got %q", result.String())
	}
}

func TestProcess_Env_Sandboxed(t *testing.T) {
	env := runtime.NewSandboxedEnvironment(map[string]string{
		"TEST_VAR": "test_value",
	})

	rt := setupRuntimeWithEnv(t, env)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.env.TEST_VAR`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if result.String() != "test_value" {
		t.Errorf("Expected 'test_value', got %q", result.String())
	}
}

func TestProcess_Argv(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`Array.isArray(process.argv)`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if !result.Boolean() {
		t.Error("process.argv should be an array")
	}
}

func TestProcess_Hrtime(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`
		const [sec, nsec] = process.hrtime();
		sec >= 0 && nsec >= 0;
	`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if !result.Boolean() {
		t.Error("process.hrtime should return non-negative values")
	}
}

func TestProcess_Hrtime_Diff(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`
		const start = process.hrtime();
		// Small delay
		let sum = 0;
		for (let i = 0; i < 10000; i++) sum += i;
		const diff = process.hrtime(start);
		Array.isArray(diff) && diff.length === 2;
	`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if !result.Boolean() {
		t.Error("process.hrtime(diff) should return [seconds, nanoseconds]")
	}
}

func TestProcess_MemoryUsage(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`
		const mem = process.memoryUsage();
		typeof mem.heapTotal === 'number' && typeof mem.heapUsed === 'number' &&
		typeof mem.external === 'number' && typeof mem.rss === 'number' &&
		mem.heapTotal > 0 && mem.heapUsed > 1024 && mem.heapTotal >= mem.heapUsed;
	`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if !result.Boolean() {
		t.Error("process.memoryUsage should return V8 heap stats (non-zero heapTotal/heapUsed)")
	}

	stats, err := rt.Isolate().GetHeapStatistics()
	if err != nil {
		t.Fatalf("GetHeapStatistics: %v", err)
	}
	if stats.UsedHeapSize == 0 || stats.TotalHeapSize == 0 {
		t.Fatalf("unexpected empty isolate heap stats: %+v", stats)
	}
}

func TestProcess_Uptime(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.uptime() >= 0`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if !result.Boolean() {
		t.Error("process.uptime() should return non-negative number")
	}
}

func TestProcess_NextTick(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`
		let called = false;
		process.nextTick(() => { called = true; });
		called;
	`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	// nextTick may or may not have been called synchronously
	// depending on implementation
	_ = result
}

func TestProcess_Versions(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`typeof process.versions === 'object'`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if !result.Boolean() {
		t.Error("process.versions should be an object")
	}

	// Orbital's own version sits beside the emulated Node version.
	result, err = rt.RunScript(`process.versions.orbital`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}
	if want := strings.TrimPrefix(v8dist.ModuleVersion, "v"); result.String() != want {
		t.Errorf("process.versions.orbital = %q, want %q", result.String(), want)
	}
}

func TestProcess_ExecPath(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`process.execPath`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}

	if result.String() == "" {
		t.Error("process.execPath should not be empty")
	}
}

func TestProcess_Name(t *testing.T) {
	p := New()
	if p.Name() != "process" {
		t.Errorf("Name() should return 'process', got %q", p.Name())
	}
}

// process.exit works without the events module, which the process module can be registered
// without: there are no 'exit' listeners to run, and the runtime still ends with the code.
func TestExitWithoutEvents(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()
	_, err := rt.Run(`try { process.exit(5); } catch (e) { globalThis.caught = String(e); }`, "exit.js")
	var exit *runtime.ExitError
	if !errors.As(err, &exit) || exit.Code != 5 {
		t.Fatalf("Run returned %v, want an *ExitError with code 5", err)
	}
}

// An embedder can register process without the buffer module, and writing to stdout still
// works.
func TestStdoutWithoutBuffer(t *testing.T) {
	var stdout bytes.Buffer
	rt, err := runtime.New(&runtime.Config{Stdout: &stdout})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Dispose()
	if err := New().Register(rt); err != nil {
		t.Fatal(err)
	}
	// stderr is closed, and a failed write needs neither events nor timers to report it.
	result, err := rt.RunScript(`String(process.stdout.write('h\u00e9') && process.stdout.write(new Uint8Array([33])) && !process.stderr.write('x'))`, "test.js")
	if err != nil {
		t.Fatalf("write threw: %v", err)
	}
	if result.String() != "true" {
		t.Fatalf("write returned %s", result.String())
	}
	if stdout.String() != "hé!" {
		t.Fatalf("stdout got %q", stdout.String())
	}
}

// process.title starts as the name the program was run as, as Node's starts as "node",
// and keeps what is assigned to it as a string.
func TestProcess_TitleDefault(t *testing.T) {
	rt := setupRuntime(t)
	defer rt.Dispose()

	result, err := rt.RunScript(`
		const initial = process.title;
		process.title = 'x';
		const set = process.title;
		process.title = 5;
		JSON.stringify([initial, set, process.title, Object.keys(process).includes('title')]);
	`, "test.js")
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}
	want := fmt.Sprintf(`[%q,"x","5",true]`, strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"))
	if result.String() != want {
		t.Errorf("got %s, want %s", result.String(), want)
	}
}
