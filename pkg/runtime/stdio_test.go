package runtime

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestStandardStreamsAreClosedByDefault(t *testing.T) {
	rt, err := New(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Dispose()
	for fd := 0; fd <= 2; fd++ {
		if _, ok := rt.StdioStream(fd).(ClosedStream); !ok {
			t.Errorf("descriptor %d is %T, want a ClosedStream", fd, rt.StdioStream(fd))
		}
	}
	if _, err := rt.Stdin().Read(make([]byte, 1)); !errors.Is(err, syscall.EPERM) {
		t.Errorf("read: %v", err)
	}
	if _, err := rt.Stdout().Write([]byte("x")); !errors.Is(err, syscall.EPERM) {
		t.Errorf("write: %v", err)
	}
	if _, err := (ClosedStream{}).Seek(0, 0); !errors.Is(err, syscall.EPERM) {
		t.Errorf("seek: %v", err)
	}
}

func TestStandardStreamsAreTheConfigured(t *testing.T) {
	in, out, errs := strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}
	rt, err := New(&Config{Stdin: in, Stdout: out, Stderr: errs})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Dispose()
	if rt.Stdin() != in || rt.Stdout() != out || rt.Stderr() != errs {
		t.Error("the runtime's streams aren't the ones in its Config")
	}
	if rt.StdioStream(0) != in || rt.StdioStream(1) != out || rt.StdioStream(2) != errs || rt.StdioStream(3) != nil {
		t.Error("StdioStream doesn't follow the descriptor numbers")
	}
}

func TestIsTerminal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	for _, stream := range []any{nil, ClosedStream{}, &bytes.Buffer{}, w} {
		if IsTerminal(stream) {
			t.Errorf("%T is reported as a terminal", stream)
		}
	}
}
