package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"proto.zip/studio/orbital/pkg/v8"
)

// The CLI starts V8 with every optimization, except in --sandbox mode, whose code isn't
// trusted and mustn't get a loop that nothing can stop.
func TestSandboxKeepsLoopsStoppable(t *testing.T) {
	const childEnv = "ORBITAL_V8_STARTUP_ARGS"
	if args := os.Getenv(childEnv); args != "" {
		os.Args = append([]string{"orbital"}, strings.Fields(args)...)
		main()
		// V8 has started by now, so this fails unless the CLI asked for it first.
		switch err := v8.AllowUnstoppableLoops(); {
		case err == nil:
			fmt.Println("result: unstoppable loops allowed")
		case errors.Is(err, v8.ErrAlreadyInitialized):
			fmt.Println("result: every loop stoppable")
		default:
			fmt.Println("result:", err)
		}
		return
	}
	for args, want := range map[string]string{
		"-e 0":                         "result: unstoppable loops allowed",
		"--sandbox -e 0":               "result: every loop stoppable",
		"-s -e 0":                      "result: every loop stoppable",
		"--title x --sandbox --eval=0": "result: every loop stoppable",
	} {
		t.Run(args, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], "-test.run=^TestSandboxKeepsLoopsStoppable$", "-test.count=1")
			cmd.Env = append(os.Environ(), childEnv+"="+args, "NODE_OPTIONS=")
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), want) {
				t.Errorf("got %v, %s; want %q", err, out, want)
			}
		})
	}
}
