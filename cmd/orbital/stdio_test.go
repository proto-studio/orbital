package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The CLI gives scripts the process's own stdin, stdout and stderr, as Node does.
func TestCLI_StandardStreams(t *testing.T) {
	script := filepath.Join(t.TempDir(), "t.js")
	if err := os.WriteFile(script, []byte(`
console.log('one');
process.stdout.write('two\n');
require('fs').writeSync(1, 'three\n');
console.error('err');
process.stdin.pipe(process.stdout);
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "ORBITAL_TEST_RUN_MAIN=1", "ORBITAL_TEST_ARGS="+script, "NODE_OPTIONS=")
	cmd.Stdin = strings.NewReader("input\n")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "one\ntwo\nthree\ninput\n" || stderr.String() != "err\n" {
		t.Errorf("stdout %q, stderr %q", out, stderr.String())
	}
}
