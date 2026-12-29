// Package console provides interfaces for console output customization.
// Implement these interfaces to control how console.log and related
// methods output data in the JavaScript runtime.
package runtime

import (
	"fmt"
	"io"
	"os"
	"sync"

	"golang.org/x/term"
)

// ANSI color codes for terminal output.
const (
	Reset     = "\033[0m"
	Bold      = "\033[1m"
	Dim       = "\033[2m"
	Italic    = "\033[3m"
	Underline = "\033[4m"

	// Foreground colors
	Black   = "\033[30m"
	Red     = "\033[31m"
	Green   = "\033[32m"
	Yellow  = "\033[33m"
	Blue    = "\033[34m"
	Magenta = "\033[35m"
	Cyan    = "\033[36m"
	White   = "\033[37m"
	Gray    = "\033[90m"

	// Bright foreground colors
	BrightRed     = "\033[91m"
	BrightGreen   = "\033[92m"
	BrightYellow  = "\033[93m"
	BrightBlue    = "\033[94m"
	BrightMagenta = "\033[95m"
	BrightCyan    = "\033[96m"
	BrightWhite   = "\033[97m"
)

// Writer defines the interface for console output.
// Implement this interface to customize where and how console output is written.
// A runtime's workers print to its writer from goroutines of their own, so a Writer must be
// safe to call from several at once.
type Writer interface {
	// Log writes a log message (console.log, console.info, console.debug)
	Log(message string)
	// Warn writes a warning message (console.warn)
	Warn(message string)
	// Error writes an error message (console.error)
	Error(message string)
	// Clear clears the console output
	Clear()
}

// Formatter defines the interface for formatting values.
// Implement this interface to customize how values are displayed.
// Like a Writer, it must be safe to call from several goroutines at once.
type Formatter interface {
	// FormatValue formats a value for display
	FormatValue(value interface{}, valueType ValueType) string
	// ColorEnabled returns whether colors are enabled
	ColorEnabled() bool
}

// ValueType represents the type of a JavaScript value for formatting.
type ValueType int

const (
	TypeUndefined ValueType = iota
	TypeNull
	TypeBoolean
	TypeNumber
	TypeString
	TypeSymbol
	TypeFunction
	TypeArray
	TypeObject
	TypeDate
	TypeRegExp
	TypeError
	TypePromise
	TypeMap
	TypeSet
)

// StandardWriter implements Writer using io.Writer. It is safe to call from several
// goroutines at once if its outputs are.
type StandardWriter struct {
	stdout io.Writer
	stderr io.Writer
}

// NewStandardWriter creates a standard writer with the given outputs.
func NewStandardWriter(stdout, stderr io.Writer) *StandardWriter {
	return &StandardWriter{
		stdout: stdout,
		stderr: stderr,
	}
}

// DefaultWriter creates a writer using the host's os.Stdout and os.Stderr. A console without
// a writer of its own doesn't use it: it writes to Config.Stdout and Config.Stderr.
func DefaultWriter() *StandardWriter {
	return NewStandardWriter(os.Stdout, os.Stderr)
}

// Log writes a message to stdout.
func (w *StandardWriter) Log(message string) {
	fmt.Fprintln(w.stdout, message)
}

// Warn writes a warning message to stderr.
func (w *StandardWriter) Warn(message string) {
	fmt.Fprintln(w.stderr, message)
}

// Error writes an error message to stderr.
func (w *StandardWriter) Error(message string) {
	fmt.Fprintln(w.stderr, message)
}

// Clear sends ANSI escape codes to clear the terminal screen.
func (w *StandardWriter) Clear() {
	fmt.Fprint(w.stdout, "\033[2J\033[H")
}

// BufferedWriter captures console output for testing or integration. Its methods can be
// called from several goroutines at once, but read its fields only once nothing is printing:
// a runtime's workers may still be, until it's disposed.
type BufferedWriter struct {
	mu            sync.Mutex
	LogMessages   []string
	WarnMessages  []string
	ErrorMessages []string
	ClearCount    int
}

// NewBufferedWriter creates a new buffered writer.
func NewBufferedWriter() *BufferedWriter {
	return &BufferedWriter{
		LogMessages:   make([]string, 0),
		WarnMessages:  make([]string, 0),
		ErrorMessages: make([]string, 0),
	}
}

// Log appends a log message to the buffer.
func (w *BufferedWriter) Log(message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.LogMessages = append(w.LogMessages, message)
}

// Warn appends a warning message to the buffer.
func (w *BufferedWriter) Warn(message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.WarnMessages = append(w.WarnMessages, message)
}

// Error appends an error message to the buffer.
func (w *BufferedWriter) Error(message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ErrorMessages = append(w.ErrorMessages, message)
}

// Clear increments the clear counter.
func (w *BufferedWriter) Clear() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ClearCount++
}

// Reset clears all captured messages.
func (w *BufferedWriter) Reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.LogMessages = w.LogMessages[:0]
	w.WarnMessages = w.WarnMessages[:0]
	w.ErrorMessages = w.ErrorMessages[:0]
	w.ClearCount = 0
}

// NoOpWriter discards all output (useful for sandboxing).
type NoOpWriter struct{}

// NewNoOpWriter creates a new NoOpWriter that discards all output.
func NewNoOpWriter() *NoOpWriter {
	return &NoOpWriter{}
}

// Log discards the message.
func (w *NoOpWriter) Log(message string) {}

// Warn discards the message.
func (w *NoOpWriter) Warn(message string) {}

// Error discards the message.
func (w *NoOpWriter) Error(message string) {}

// Clear is a no-op.
func (w *NoOpWriter) Clear() {}

// ColorFormatter formats values with ANSI colors like Node.js.
type ColorFormatter struct {
	colors    bool
	maxDepth  int
	maxLength int
}

// NewColorFormatter creates a new color formatter.
// If colors is true, ANSI color codes will be included in output.
func NewColorFormatter(colors bool) *ColorFormatter {
	return &ColorFormatter{
		colors:    colors,
		maxDepth:  4,
		maxLength: 100,
	}
}

// AutoColorFormatter creates a formatter with colors if the host's os.Stdout is a terminal.
func AutoColorFormatter() *ColorFormatter {
	// Check if stdout is a terminal
	colors := term.IsTerminal(int(os.Stdout.Fd()))
	return NewColorFormatter(colors)
}

// ColorEnabled returns whether ANSI colors are enabled.
func (f *ColorFormatter) ColorEnabled() bool {
	return f.colors
}

// FormatValue formats a value with optional ANSI color codes based on its type.
func (f *ColorFormatter) FormatValue(value interface{}, valueType ValueType) string {
	str := fmt.Sprintf("%v", value)

	if !f.colors {
		return str
	}

	switch valueType {
	case TypeUndefined:
		return Gray + str + Reset
	case TypeNull:
		return Bold + str + Reset
	case TypeBoolean:
		return BrightYellow + str + Reset
	case TypeNumber:
		return BrightYellow + str + Reset
	case TypeString:
		return BrightGreen + str + Reset
	case TypeSymbol:
		return Green + str + Reset
	case TypeFunction:
		return Cyan + str + Reset
	case TypeDate:
		return Magenta + str + Reset
	case TypeRegExp:
		return BrightRed + str + Reset
	case TypeError:
		return Red + str + Reset
	case TypeArray, TypeObject, TypeMap, TypeSet:
		return str // Objects and arrays don't get colored, but their contents do
	case TypePromise:
		return Cyan + str + Reset
	default:
		return str
	}
}

// SetMaxDepth sets the maximum depth for object inspection.
func (f *ColorFormatter) SetMaxDepth(depth int) {
	f.maxDepth = depth
}

// SetMaxLength sets the maximum string length before truncation.
func (f *ColorFormatter) SetMaxLength(length int) {
	f.maxLength = length
}

// PlainFormatter formats values without any colors.
type PlainFormatter struct{}

// NewPlainFormatter creates a new PlainFormatter with no color support.
func NewPlainFormatter() *PlainFormatter {
	return &PlainFormatter{}
}

// ColorEnabled always returns false.
func (f *PlainFormatter) ColorEnabled() bool {
	return false
}

// FormatValue formats a value without any color codes.
func (f *PlainFormatter) FormatValue(value interface{}, valueType ValueType) string {
	return fmt.Sprintf("%v", value)
}
