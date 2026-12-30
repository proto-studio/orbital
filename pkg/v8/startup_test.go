package v8_test

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"proto.zip/studio/orbital/pkg/v8"
)

const startupChildEnv = "ORBITAL_V8_STARTUP_CHILD"

// AllowUnstoppableLoops applies only to a V8 that hasn't started, and says so when it's too
// late. V8 starts once per process, so each order gets a process of its own.
func TestAllowUnstoppableLoopsBeforeStart(t *testing.T) {
	orders := map[string]func(t *testing.T){
		"before": func(t *testing.T) {
			if err := v8.AllowUnstoppableLoops(); err != nil {
				t.Fatalf("before V8 starts: %v", err)
			}
			if err := v8.Initialize(); err != nil {
				t.Fatal(err)
			}
			if err := v8.AllowUnstoppableLoops(); err != nil {
				t.Fatalf("again, once V8 started with it: %v", err)
			}
		},
		"after": func(t *testing.T) {
			iso, err := v8.NewIsolate()
			if err != nil {
				t.Fatal(err)
			}
			defer iso.Dispose()
			for range 2 {
				if err := v8.AllowUnstoppableLoops(); !errors.Is(err, v8.ErrAlreadyInitialized) {
					t.Fatalf("after V8 started: %v, want ErrAlreadyInitialized", err)
				}
			}
		},
	}
	if order := os.Getenv(startupChildEnv); order != "" {
		orders[order](t)
		return
	}
	for order := range orders {
		t.Run(order, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestAllowUnstoppableLoopsBeforeStart$", "-test.count=1")
			cmd.Env = append(os.Environ(), startupChildEnv+"="+order)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("child process failed: %v\n%s", err, out)
			}
		})
	}
}
