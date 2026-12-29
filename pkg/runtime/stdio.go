package runtime

import (
	"io"
	"syscall"

	"golang.org/x/term"
)

// ClosedStream is a standard stream that refuses every read and write with EPERM. The runtime
// uses it for a Config.Stdin, Stdout or Stderr that is nil.
type ClosedStream struct{}

// Read always fails with EPERM.
func (ClosedStream) Read([]byte) (int, error) { return 0, syscall.EPERM }

// Write always fails with EPERM.
func (ClosedStream) Write([]byte) (int, error) { return 0, syscall.EPERM }

// Seek always fails with EPERM, so a read at a position fails as any other does.
func (ClosedStream) Seek(int64, int) (int64, error) { return 0, syscall.EPERM }

// Stdin returns what process.stdin and descriptor 0 read: Config.Stdin, or a ClosedStream.
func (rt *Runtime) Stdin() io.Reader {
	return rt.stdin
}

// Stdout returns what process.stdout, descriptor 1 and console write to: Config.Stdout, or a
// ClosedStream.
func (rt *Runtime) Stdout() io.Writer {
	return rt.stdout
}

// Stderr returns what process.stderr, descriptor 2 and console's errors and warnings write
// to: Config.Stderr, or a ClosedStream.
func (rt *Runtime) Stderr() io.Writer {
	return rt.stderr
}

// StdioStream returns the stream behind descriptor 0, 1 or 2, as Stdin, Stdout and Stderr
// do, or nil for any other descriptor.
func (rt *Runtime) StdioStream(fd int) any {
	switch fd {
	case 0:
		return rt.stdin
	case 1:
		return rt.stdout
	case 2:
		return rt.stderr
	}
	return nil
}

// IsTerminal reports whether stream, such as one of Config's standard streams, is a
// terminal: an *os.File, or anything else with an Fd method, open on one.
func IsTerminal(stream any) bool {
	file, ok := stream.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(file.Fd()))
}
