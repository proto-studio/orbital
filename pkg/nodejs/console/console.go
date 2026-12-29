// Package console implements the Node.js console module.
package console

import (
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"proto.zip/studio/orbital/pkg/nodejs/internal/inspectjs"
	"proto.zip/studio/orbital/pkg/runtime"
	"proto.zip/studio/orbital/pkg/v8"
)

//go:embed console_module.js
var consoleModuleJS string

//go:embed console_inspect.js
var consoleInspectJS string

// Console provides console logging functionality.
type Console struct {
	// custom holds the writer and formatter the embedder gave, shared with the consoles
	// from Child. Without them, the console uses the runtime's standard streams, set
	// during Register.
	custom       *customOutput
	stdWriter    runtime.Writer
	stdFormatter runtime.Formatter

	timers     map[string]time.Time
	counts     map[string]int
	groupDepth int

	// errorTools is the {classify} object installed during Register. classify
	// reports whether a value is an Error.
	errorTools *v8.Value
	// tracked counts the objects being printed, one inside another, that inspect's tracker
	// follows; see track.
	tracked int
	// shallow is set while %s prints an object, which it does with a depth of 0.
	shallow bool
	// thrown is what user code threw while the console was formatting, like a toJSON under %j
	// or a toString under %s. As in Node, formatting stops, nothing is written, and the console
	// method throws it.
	thrown *v8.Value

	// splitNUL is the function compiled from splitAtNUL.
	splitNUL *v8.Value
	// inspect holds the functions from console_inspect.js.
	inspect *v8.Value
	// ctx makes the values passed to console_inspect.js.
	ctx *v8.Context
}

// customOutput is the writer and formatter an embedder gave a console, each nil if it gave
// none. The runtime's workers read them on goroutines of their own.
type customOutput struct {
	writer    atomic.Pointer[runtime.Writer]
	formatter atomic.Pointer[runtime.Formatter]
}

// New creates a new Console module that writes to the runtime's Config.Stdout and
// Config.Stderr, in color if Stdout is a terminal.
func New() *Console {
	return NewWithWriterAndFormatter(nil, nil)
}

// NewWithWriter creates a Console with a custom writer.
func NewWithWriter(w runtime.Writer) *Console {
	return NewWithWriterAndFormatter(w, nil)
}

// NewWithWriterAndFormatter creates a Console with custom writer and formatter. A nil one is
// the default New uses.
func NewWithWriterAndFormatter(w runtime.Writer, f runtime.Formatter) *Console {
	c := newConsole(&customOutput{})
	c.SetWriter(w)
	c.SetFormatter(f)
	return c
}

// Child creates a Console for a runtime that c's runtime starts, such as a worker. It prints
// with the writer and formatter c has, including ones set later, and otherwise to its own
// runtime's Config.Stdout and Config.Stderr.
func (c *Console) Child() *Console {
	return newConsole(c.custom)
}

func newConsole(custom *customOutput) *Console {
	return &Console{
		custom: custom,
		timers: make(map[string]time.Time),
		counts: make(map[string]int),

		// Until Register gives them the runtime's streams.
		stdWriter:    runtime.NewNoOpWriter(),
		stdFormatter: runtime.NewPlainFormatter(),
	}
}

// Writer returns the current writer.
func (c *Console) Writer() runtime.Writer {
	if w := c.custom.writer.Load(); w != nil {
		return *w
	}
	return c.stdWriter
}

// Formatter returns the current formatter.
func (c *Console) Formatter() runtime.Formatter {
	if f := c.custom.formatter.Load(); f != nil {
		return *f
	}
	return c.stdFormatter
}

// SetWriter sets the console writer. nil goes back to the runtime's Config.Stdout and
// Config.Stderr. The workers and loader realms of a runtime from nodejs.New use the writer
// too, including ones already running, so it must be safe to call from several goroutines at
// once.
func (c *Console) SetWriter(w runtime.Writer) {
	if w == nil {
		c.custom.writer.Store(nil)
		return
	}
	c.custom.writer.Store(&w)
}

// SetFormatter sets the console formatter. nil goes back to the default. Workers
// use it too, as they do the writer.
func (c *Console) SetFormatter(f runtime.Formatter) {
	if f == nil {
		c.custom.formatter.Store(nil)
		return
	}
	c.custom.formatter.Store(&f)
}

// Name returns the module name.
func (c *Console) Name() string {
	return "console"
}

// released wraps cb, a console method, which answers nothing, so that the handles of the
// values it reads while printing, its arguments among them, are released when it returns. A
// printed value's every key and entry is one, and kept, they'd add up with every call.
func (c *Console) released(cb v8.FunctionCallback) v8.FunctionCallback {
	return func(info *v8.FunctionCallbackInfo) *v8.Value {
		info.Context().ReleaseAfter(func() { cb(info) })
		for _, arg := range info.Args() {
			arg.Release()
		}
		info.This().Release()
		return nil
	}
}

// Register sets up the console global object.
func (c *Console) Register(rt *runtime.Runtime) error {
	if err := c.installErrorClass(rt); err != nil {
		return err
	}

	c.stdWriter = runtime.NewStandardWriter(rt.Stdout(), rt.Stderr())
	c.stdFormatter = runtime.NewColorFormatter(runtime.IsTerminal(rt.Stdout()))

	iso := rt.Isolate()
	ctx := rt.Context()
	c.ctx = ctx

	// Create console object
	consoleObj, err := ctx.NewObject()
	if err != nil {
		return err
	}

	// runtime.log
	logFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.createLogFunc("log"))))
	if err != nil {
		return err
	}
	logVal, err := logFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("log", logVal); err != nil {
		return err
	}

	// runtime.info (alias for log)
	if err := consoleObj.Set("info", logVal); err != nil {
		return err
	}

	// runtime.debug (alias for log)
	if err := consoleObj.Set("debug", logVal); err != nil {
		return err
	}

	// runtime.warn
	warnFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.createLogFunc("warn"))))
	if err != nil {
		return err
	}
	warnVal, err := warnFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("warn", warnVal); err != nil {
		return err
	}

	// runtime.error
	errorFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.createLogFunc("error"))))
	if err != nil {
		return err
	}
	errorVal, err := errorFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("error", errorVal); err != nil {
		return err
	}

	// runtime.assert
	assertFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.assertFunc)))
	if err != nil {
		return err
	}
	assertVal, err := assertFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("assert", assertVal); err != nil {
		return err
	}

	// runtime.clear
	clearFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.clearFunc)))
	if err != nil {
		return err
	}
	clearVal, err := clearFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("clear", clearVal); err != nil {
		return err
	}

	// runtime.count
	countFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.countFunc)))
	if err != nil {
		return err
	}
	countVal, err := countFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("count", countVal); err != nil {
		return err
	}

	// runtime.countReset
	countResetFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.countResetFunc)))
	if err != nil {
		return err
	}
	countResetVal, err := countResetFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("countReset", countResetVal); err != nil {
		return err
	}

	// runtime.time
	timeFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.timeFunc)))
	if err != nil {
		return err
	}
	timeVal, err := timeFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("time", timeVal); err != nil {
		return err
	}

	// runtime.timeEnd
	timeEndFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.timeEndFunc)))
	if err != nil {
		return err
	}
	timeEndVal, err := timeEndFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("timeEnd", timeEndVal); err != nil {
		return err
	}

	// runtime.timeLog
	timeLogFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.timeLogFunc)))
	if err != nil {
		return err
	}
	timeLogVal, err := timeLogFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("timeLog", timeLogVal); err != nil {
		return err
	}

	// runtime.trace
	traceFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.traceFunc)))
	if err != nil {
		return err
	}
	traceVal, err := traceFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("trace", traceVal); err != nil {
		return err
	}

	// runtime.table
	tableFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.tableFunc)))
	if err != nil {
		return err
	}
	tableVal, err := tableFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("table", tableVal); err != nil {
		return err
	}

	// runtime.dir
	dirFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.dirFunc)))
	if err != nil {
		return err
	}
	dirVal, err := dirFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("dir", dirVal); err != nil {
		return err
	}

	// runtime.dirxml (alias for log in non-browser)
	if err := consoleObj.Set("dirxml", logVal); err != nil {
		return err
	}

	// runtime.group
	groupFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.groupFunc)))
	if err != nil {
		return err
	}
	groupVal, err := groupFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("group", groupVal); err != nil {
		return err
	}

	// runtime.groupCollapsed (same as group in terminal)
	if err := consoleObj.Set("groupCollapsed", groupVal); err != nil {
		return err
	}

	// runtime.groupEnd
	groupEndFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.groupEndFunc)))
	if err != nil {
		return err
	}
	groupEndVal, err := groupEndFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("groupEnd", groupEndVal); err != nil {
		return err
	}

	// runtime.profile (no-op stub)
	noopFn, err := iso.NewFunctionTemplate(c.released(c.rethrowing(c.noopFunc)))
	if err != nil {
		return err
	}
	noopVal, err := noopFn.GetFunction(ctx)
	if err != nil {
		return err
	}
	if err := consoleObj.Set("profile", noopVal); err != nil {
		return err
	}
	if err := consoleObj.Set("profileEnd", noopVal); err != nil {
		return err
	}
	if err := consoleObj.Set("timeStamp", noopVal); err != nil {
		return err
	}

	// Set console as global
	if err := rt.SetGlobal("console", consoleObj); err != nil {
		return err
	}

	c.splitNUL, err = rt.RunScript(splitAtNUL, "console_text.js")
	if err != nil {
		return err
	}
	// console_inspect.js formats with the code it shares with util, passed in as inspectShared.
	shared, err := inspectjs.Load(rt)
	if err != nil {
		return err
	}
	makeInspect, err := rt.RunScript("(function (inspectShared) { return (\n"+consoleInspectJS+"\n); })", "console_inspect.js")
	if err != nil {
		return err
	}
	if c.inspect, err = makeInspect.Call(nil, shared); err != nil {
		return err
	}

	// Expose require('console') with a Console class (see console_module.js).
	if _, err := rt.RunScript(consoleModuleJS, "console_module.js"); err != nil {
		return err
	}

	return nil
}

// splitAtNUL is called from text. It answers null for the usual string without a NUL.
const splitAtNUL = `(s) => s.includes('\0') ? s.split('\0') : null`

// text returns the string form of a value. Value.String() stops at the first NUL, so a string
// holding one is read a piece at a time. Each piece comes back as UTF-8, which is what Node's
// console writes.
func (c *Console) text(v *v8.Value) string {
	if !v.IsString() || c.splitNUL == nil {
		return v.String()
	}
	pieces, err := c.splitNUL.Call(nil, v)
	if err != nil || pieces == nil || !pieces.IsArray() {
		return v.String()
	}
	parts := make([]string, pieces.ArrayLength())
	for i := range parts {
		piece, err := pieces.GetIndex(i)
		if err != nil {
			return v.String()
		}
		parts[i] = piece.String()
	}
	// \x00 is NUL: the string was split at each NUL, so joining with it puts them back.
	return strings.Join(parts, "\x00")
}

// quoted renders a string nested in an array or object at level, quoted and escaped as Node
// does, and split across lines when it's too long and holds newlines.
func (c *Console) quoted(v *v8.Value, level int) string {
	if lvl := c.integer(level); lvl != nil {
		if s, ok := c.inspectCall("string", v, lvl); ok {
			return s
		}
	}
	if s, ok := c.inspectCall("quote", v); ok {
		return s
	}
	// \x00 is NUL, which Node prints inside a nested string as the escape \x00.
	return "'" + strings.ReplaceAll(c.text(v), "\x00", `\x00`) + "'"
}

// inspectCall calls a function from console_inspect.js. It reports false if the function
// returned anything but a string.
func (c *Console) inspectCall(name string, args ...*v8.Value) (string, bool) {
	result := c.inspectValue(name, args...)
	if result == nil || !result.IsString() {
		return "", false
	}
	return result.String(), true
}

// inspectValue calls a function from console_inspect.js and returns its result.
func (c *Console) inspectValue(name string, args ...*v8.Value) *v8.Value {
	// Once user code has thrown, nothing more is formatted: the method throws instead.
	if c.inspect == nil || c.thrown != nil {
		return nil
	}
	fn, err := c.inspect.Get(name)
	if err != nil || fn == nil || !fn.IsFunction() {
		return nil
	}
	result, err := fn.CallKeepingThrown(nil, args...)
	if err != nil {
		var jsErr *v8.JSError
		if errors.As(err, &jsErr) && jsErr.Value != nil {
			if coercions[name] {
				c.thrown = jsErr.Value
			} else {
				// Not passed on, so its handle is released now.
				jsErr.Value.Release()
			}
		}
		return nil
	}
	return result
}

// coercions are the console_inspect.js functions that convert a value as Node's format does,
// by calling its toString, Symbol.toPrimitive, valueOf or toJSON: what those throw, Node's
// console methods throw too. What the others run into while describing a value is no error
// of the value's, and is left out as before.
var coercions = map[string]bool{"text": true, "json": true, "decimal": true, "integer": true, "float": true}

// out is where the console writes: its writer, or nowhere once user code has thrown, since
// the method then throws rather than printing.
func (c *Console) out() runtime.Writer {
	if c.thrown != nil {
		return discard{}
	}
	return c.Writer()
}

// discard writes nothing.
type discard struct{}

func (discard) Log(string)   {}
func (discard) Warn(string)  {}
func (discard) Error(string) {}
func (discard) Clear()       {}

// rethrowing wraps cb, a console method, so that what user code threw while it formatted,
// which stopped it, is thrown again to its caller, as Node's console methods let it through.
func (c *Console) rethrowing(cb v8.FunctionCallback) v8.FunctionCallback {
	return func(info *v8.FunctionCallbackInfo) *v8.Value {
		// A console call made while another formats, from a getter say, has its own.
		saved := c.thrown
		c.thrown = nil
		result := cb(info)
		thrown := c.thrown
		c.thrown = saved
		if thrown != nil {
			info.Context().ThrowValue(thrown)
			// V8 holds the exception now; the handle is no longer needed.
			thrown.Release()
			return nil
		}
		return result
	}
}

// indent indents each line of message by the current group's indentation.
func (c *Console) indent(message string) string {
	if c.groupDepth == 0 {
		return message
	}
	indent := strings.Repeat("  ", c.groupDepth)
	return indent + strings.ReplaceAll(message, "\n", "\n"+indent)
}

// createLogFunc creates a logging function for the given level.
func (c *Console) createLogFunc(level string) v8.FunctionCallback {
	return func(info *v8.FunctionCallbackInfo) *v8.Value {
		message := c.indent(c.formatLog(info.Args()))

		switch level {
		case "warn":
			c.out().Warn(message)
		case "error":
			c.out().Error(message)
		default:
			c.out().Log(message)
		}
		return nil
	}
}

// formatLog implements Node's util.format() semantics used by console.*: when
// the first argument is a string containing printf-style specifiers
// (%s %d %i %f %j %o %O %c %%), subsequent arguments are substituted in place;
// any leftover arguments are appended space-separated. Without specifiers the
// arguments are simply joined by spaces.
func (c *Console) formatLog(args []*v8.Value) string {
	if len(args) == 0 {
		return ""
	}

	first := args[0]
	if first != nil && first.IsString() {
		f := c.text(first)
		if strings.IndexByte(f, '%') >= 0 {
			var b strings.Builder
			argi := 1
			for i := 0; i < len(f); i++ {
				if f[i] != '%' || i+1 >= len(f) {
					b.WriteByte(f[i])
					continue
				}
				spec := f[i+1]
				switch spec {
				case 's':
					if argi < len(args) {
						b.WriteString(c.specString(args[argi]))
						argi++
					} else {
						b.WriteString("%s")
					}
				case 'd', 'i':
					if argi < len(args) {
						b.WriteString(c.specInt(args[argi], spec))
						argi++
					} else {
						b.WriteByte('%')
						b.WriteByte(spec)
					}
				case 'f':
					if argi < len(args) {
						b.WriteString(c.specFloat(args[argi]))
						argi++
					} else {
						b.WriteString("%f")
					}
				case 'j':
					// Node's %j is JSON.stringify, so an Error, an ArrayBuffer or
					// a DataView becomes {} plus any enumerable own data. A value
					// JSON.stringify throws on falls back to inspection.
					if argi < len(args) {
						if s, ok := c.inspectCall("json", args[argi]); ok {
							b.WriteString(s)
						} else if c.thrown == nil {
							b.WriteString(c.formatValue(args[argi]))
						}
						argi++
					} else {
						b.WriteString("%j")
					}
				case 'o', 'O':
					if argi < len(args) {
						b.WriteString(c.formatValue(args[argi]))
						argi++
					} else {
						b.WriteByte('%')
						b.WriteByte(spec)
					}
				case 'c':
					// CSS directive: consume an argument, emit nothing.
					if argi < len(args) {
						argi++
					} else {
						b.WriteString("%c")
					}
				case '%':
					b.WriteByte('%')
				default:
					b.WriteByte('%')
					b.WriteByte(spec)
				}
				i++ // consumed the specifier character
				// What user code threw stops the formatting, as in Node: no later argument
				// is converted.
				if c.thrown != nil {
					return ""
				}
			}
			for ; argi < len(args) && c.thrown == nil; argi++ {
				b.WriteByte(' ')
				b.WriteString(c.formatValue(args[argi]))
			}
			return b.String()
		}
	}

	parts := make([]string, len(args))
	for i, arg := range args {
		if c.thrown != nil {
			break
		}
		parts[i] = c.formatValue(arg)
	}
	return strings.Join(parts, " ")
}

// specString renders a value for %s: strings pass through unquoted, other values as inspect's
// text gives them, and other objects inspected with a depth of 0.
func (c *Console) specString(v *v8.Value) string {
	if v == nil || v.IsUndefined() {
		return "undefined"
	}
	if v.IsString() {
		return c.text(v)
	}
	if v.IsNumber() {
		return number(v)
	}
	// Through c.text, which keeps a NUL that a custom toString may return. A proxy converts
	// itself, as in Node, its target deciding only whether it has a custom conversion.
	if text := c.inspectValue("text", v); text != nil && text.IsString() {
		return c.text(text)
	}
	if !v.IsObject() || v.IsFunction() {
		return v.String()
	}
	if target, revoked := proxyTarget(v); revoked {
		return revokedProxy
	} else if target != nil {
		// The target's handle is made for this print, and released once it's done.
		defer target.Release()
		v = target
	}
	// Any other object is inspected with a depth of 0.
	saved := c.shallow
	c.shallow = true
	defer func() { c.shallow = saved }()
	if v.IsArray() {
		return c.fresh(func() string { return c.formatArrayWithDepth(v, 1) })
	}
	return c.fresh(func() string { return c.formatObjectWithDepth(v, 1) })
}

// specInt renders a value for %d, which prints Number(value), or %i, which prints parseInt of
// it. A BigInt keeps its n for both. A number under %d prints here; anything else is converted
// by inspect's numeric, as parseInt reads a number's text (2 ** 70 is 1.1805916207174113e+21).
func (c *Console) specInt(v *v8.Value, spec byte) string {
	if spec == 'd' && v != nil && v.IsNumber() {
		return number(v)
	}
	name := "decimal"
	if spec == 'i' {
		name = "integer"
	}
	if s, ok := c.inspectCall(name, v); ok {
		return s
	}
	return "NaN"
}

// specFloat renders a value for %f, which is parseFloat of the value's text: negative zero
// becomes 0, and a BigInt becomes the nearest number.
func (c *Console) specFloat(v *v8.Value) string {
	if v != nil && v.IsNumber() {
		if v.Number() == 0 {
			return "0"
		}
		return v.String()
	}
	if s, ok := c.inspectCall("float", v); ok {
		return s
	}
	return "NaN"
}

// formatValue formats a v8.Value with type-based coloring.
func (c *Console) formatValue(v *v8.Value) string {
	if v == nil {
		return c.Formatter().FormatValue("undefined", runtime.TypeUndefined)
	}
	if v.IsUndefined() {
		return c.Formatter().FormatValue("undefined", runtime.TypeUndefined)
	}
	if v.IsNull() {
		return c.Formatter().FormatValue("null", runtime.TypeNull)
	}
	if v.IsBoolean() {
		return c.Formatter().FormatValue(v.String(), runtime.TypeBoolean)
	}
	if v.IsNumber() {
		return c.Formatter().FormatValue(number(v), runtime.TypeNumber)
	}
	if v.IsString() {
		// For runtime.log, strings are printed without quotes and without color
		// Only in inspect/dir mode do strings get quoted and colored
		return c.text(v)
	}
	if target, revoked := proxyTarget(v); revoked {
		return revokedProxy
	} else if target != nil {
		// The target's handle is made for this print, and released once it's done.
		defer target.Release()
		v = target
	}
	if v.IsFunction() {
		return c.Formatter().FormatValue("[Function]", runtime.TypeFunction)
	}
	if v.IsArray() {
		return c.fresh(func() string { return c.formatArray(v) })
	}
	if v.IsObject() {
		return c.fresh(func() string { return c.formatObject(v) })
	}
	return c.formatOther(v)
}

// formatValueQuoted formats a value with quotes for strings (used in arrays/objects).
func (c *Console) formatValueQuoted(v *v8.Value) string {
	return c.fresh(func() string { return c.formatValueQuotedWithDepth(v, 2) })
}

// fresh runs format, which prints a value from the top, with a tracker of its own when another
// console call is printing already, like one a getter makes, so that the objects the outer call
// is printing aren't taken for cycles.
func (c *Console) fresh(format func() string) string {
	if c.tracked == 0 {
		return format()
	}
	saved := c.tracked
	c.inspectValue("suspend")
	c.tracked = 0
	defer func() {
		c.inspectValue("resume")
		c.tracked = saved
	}()
	return format()
}

// formatValueQuotedWithDepth formats a value held by an object at depth: strings are quoted,
// and arrays and objects are formatted one level deeper.
func (c *Console) formatValueQuotedWithDepth(v *v8.Value, depth int) string {
	if v == nil {
		return c.Formatter().FormatValue("undefined", runtime.TypeUndefined)
	}
	if v.IsUndefined() {
		return c.Formatter().FormatValue("undefined", runtime.TypeUndefined)
	}
	if v.IsNull() {
		return c.Formatter().FormatValue("null", runtime.TypeNull)
	}
	if v.IsBoolean() {
		return c.Formatter().FormatValue(v.String(), runtime.TypeBoolean)
	}
	if v.IsNumber() {
		return c.Formatter().FormatValue(number(v), runtime.TypeNumber)
	}
	if v.IsString() {
		// In arrays/objects, strings are quoted and colored
		quoted := c.quoted(v, c.level(depth-1))
		return c.Formatter().FormatValue(quoted, runtime.TypeString)
	}
	if target, revoked := proxyTarget(v); revoked {
		return revokedProxy
	} else if target != nil {
		// The target's handle is made for this print, and released once it's done.
		defer target.Release()
		v = target
	}
	if v.IsFunction() {
		return c.Formatter().FormatValue("[Function]", runtime.TypeFunction)
	}
	if v.IsArray() {
		return c.formatArrayWithDepth(v, depth-1)
	}
	if v.IsObject() {
		return c.formatObjectWithDepth(v, depth-1)
	}
	return c.formatOther(v)
}

// revokedProxy is how Node prints a proxy that was revoked.
const revokedProxy = "<Revoked Proxy>"

// proxyTarget answers what to print for v when it's a proxy: its target, following proxies of
// proxies, which Node prints in its place so that none of the proxy's traps run, or revoked
// when it was revoked. It answers nil for anything else. The caller releases the target.
func proxyTarget(v *v8.Value) (target *v8.Value, revoked bool) {
	if !v.IsObject() {
		return nil, false
	}
	t, ok := v.ProxyTarget()
	if !ok {
		return nil, false
	}
	if t == nil || t.IsNull() {
		t.Release()
		return nil, true
	}
	return t, false
}

// number is the text of a number, with negative zero as -0 like Node.
func number(v *v8.Value) string {
	if n := v.Number(); n == 0 && math.Signbit(n) {
		return "-0"
	}
	return v.String()
}

// primitive is how inspect prints a primitive that isn't a string, like a BigInt with its n.
func (c *Console) primitive(v *v8.Value) string {
	if s, ok := c.inspectCall("primitive", v); ok {
		return s
	}
	return v.String()
}

// formatOther formats a BigInt or a symbol, the primitives the cases above don't cover.
func (c *Console) formatOther(v *v8.Value) string {
	if t, _ := c.inspectCall("type", v); t == "symbol" {
		return c.Formatter().FormatValue(c.primitive(v), runtime.TypeSymbol)
	}
	// A BigInt is colored as a number.
	return c.Formatter().FormatValue(c.primitive(v), runtime.TypeNumber)
}

// topDepth is the depth a top-level value is formatted at. Depth counts down as values nest,
// and one at depth 0 is cut short, so the values three objects in (Node's default depth of 2
// counts from 0) are the last printed in full.
const topDepth = 3

// level is how many objects a value formatted at depth sits inside.
func (c *Console) level(depth int) int {
	return c.top() - depth
}

// top is the depth the value being printed started at: topDepth, or 1 for %s, which inspects
// objects with a depth of 0.
func (c *Console) top() int {
	if c.shallow {
		return 1
	}
	return topDepth
}

// formatArray formats an array value with colored elements.
func (c *Console) formatArray(v *v8.Value) string {
	return c.formatArrayWithDepth(v, topDepth)
}

// formatArrayWithDepth formats an array at depth, showing at most maxArrayLength elements.
func (c *Console) formatArrayWithDepth(v *v8.Value, depth int) string {
	length := v.ArrayLength()
	// The keys printed after the elements. An empty array without any prints as [].
	var keys []*v8.Value
	// Their handles are released once printed, as they're made anew for each array.
	defer func() { releaseAll(keys) }()
	if length == 0 {
		if keys = c.nonIndexKeys(v); len(keys) == 0 {
			// What goes before the bracket: a subclass's name, say. reduceArray adds it otherwise.
			prefix, _ := c.inspectCall("arrayPrefix", v, c.integer(c.level(depth)))
			return prefix + "[]"
		}
	}
	circular, done := c.track(v)
	if done == nil {
		return circular
	}
	defer done()
	if depth <= 0 {
		if s, ok := c.inspectCall("cut", v); ok {
			return s
		}
		return "[Array]"
	}
	c.enter(depth)
	shown := length
	if n := c.inspectValue("shown", c.integer(length)); n != nil && n.IsNumber() {
		shown = int(n.Number())
	}
	parts := make([]string, 0, shown+1)
	// Whether the elements are all numbers decides how columns align.
	numbers := true
	for i := 0; i < shown; i++ {
		elem, err := v.GetIndex(i)
		if err != nil || elem == nil {
			numbers = false
			parts = append(parts, c.Formatter().FormatValue("undefined", runtime.TypeUndefined))
		} else {
			numbers = numbers && elem.IsNumber()
			parts = append(parts, c.formatValueQuotedWithDepth(elem, depth))
		}
	}
	if shown < length {
		if more, ok := c.inspectCall("more", c.integer(length-shown)); ok {
			parts = append(parts, more)
		}
	}
	// A nonempty array's keys are looked for once its elements are read, as Node does, since
	// listing them can run a proxy's trap; past the depth limit, where it's only named, never.
	if length > 0 {
		keys = c.nonIndexKeys(v)
	}
	parts = append(parts, c.formatProperties(v, keys, depth)...)
	ref := c.leave()
	if s, ok := c.reduceJS("reduceArray", parts, c.integer(c.level(depth)), c.boolean(numbers), c.refArg(ref), v, c.integer(shown)); ok {
		return s
	}
	return withRef(ref, multilineBraces("[", "]", parts))
}

// formatObject formats an object value.
func (c *Console) formatObject(v *v8.Value) string {
	return c.formatObjectWithDepth(v, topDepth)
}

// formatObjectWithDepth formats an object at depth.
func (c *Console) formatObjectWithDepth(v *v8.Value, depth int) string {
	circular, done := c.track(v)
	if done == nil {
		return circular
	}
	defer done()
	// Errors are formatted even past the depth limit: Node still prints the
	// stack for an Error that has no extra fields.
	if s, ok := c.tryFormatError(v, depth); ok {
		return s
	}
	if depth <= 0 {
		if s, ok := c.inspectCall("cut", v); ok {
			return s
		}
	}
	if s, ok := c.formatView(v, depth); ok {
		return s
	}
	if s, ok := c.formatBinary(v, depth); ok {
		return s
	}
	if s, ok := c.formatCollection(v, depth); ok {
		return s
	}
	if scalar := c.inspectValue("scalar", v, c.integer(c.level(depth))); scalar != nil && scalar.IsObject() {
		return c.formatScalar(v, scalar, depth)
	}

	names := c.propertyNames(v)
	if len(names) == 0 {
		// What goes before the brace: a class's name, or [Object: null prototype]. reduceObject
		// adds it otherwise.
		prefix, _ := c.inspectCall("objectPrefix", v, c.integer(c.level(depth)))
		return prefix + "{}"
	}
	// Past the depth limit, a value with properties is never expanded, which also bounds the
	// recursion through one that holds itself.
	if depth <= 0 {
		return "[Object]"
	}

	c.enter(depth)
	parts := c.formatProperties(v, names, depth)
	if len(parts) == 0 {
		prefix, _ := c.inspectCall("objectPrefix", v, c.integer(c.level(depth)))
		return prefix + "{}"
	}
	ref := c.leave()
	if s, ok := c.reduceJS("reduceObject", parts, c.integer(c.level(depth)), v, c.refArg(ref)); ok {
		return s
	}
	return withRef(ref, multilineBraces("{", "}", parts))
}

// formatScalar formats a Date or RegExp, which inspect's scalar describes as { text, date }, as
// its text followed by any properties of its own. A Date past the depth limit with properties
// never gets here, as cut names it.
func (c *Console) formatScalar(v, scalar *v8.Value, depth int) string {
	textVal, err := scalar.Get("text")
	if err != nil || textVal == nil {
		return "{}"
	}
	kind := runtime.TypeRegExp
	if date, err := scalar.Get("date"); err == nil && date != nil && date.Boolean() {
		kind = runtime.TypeDate
	}
	text := c.Formatter().FormatValue(textVal.String(), kind)
	// Past the depth limit, a RegExp leaves its properties out.
	names := c.propertyNames(v)
	if len(names) == 0 || depth <= 0 {
		return text
	}
	c.enter(depth)
	return c.reduce(c.formatProperties(v, names, depth), "{", "}", depth, text)
}

// formatCollection prints a Map or Set: the entries inspect's collection gives for it, then its
// own properties. It reports false for anything else.
func (c *Console) formatCollection(v *v8.Value, depth int) (string, bool) {
	coll := c.inspectValue("collection", v, c.integer(c.level(depth)))
	if coll == nil || !coll.IsObject() {
		return "", false
	}
	nameVal, err := coll.Get("name")
	if err != nil || nameVal == nil {
		return "", false
	}
	name := nameVal.String()
	isMap := false
	if m, err := coll.Get("map"); err == nil && m != nil {
		isMap = m.Boolean()
	}
	entries, err := coll.Get("entries")
	if err != nil || entries == nil || !entries.IsArray() {
		return "", false
	}
	more, err := coll.Get("more")
	if err != nil || more == nil || !more.IsNumber() {
		return "", false
	}
	names := c.propertyNames(v)
	n := entries.ArrayLength()
	if n == 0 && more.Number() == 0 && len(names) == 0 {
		return name + " {}", true
	}

	c.enter(depth)
	var parts []string
	for i := 0; i < n; i++ {
		entry, err := entries.GetIndex(i)
		if err != nil || entry == nil {
			continue
		}
		s := c.formatValueQuotedWithDepth(entry, depth)
		// A Map's keys and values take turns.
		if isMap && i+1 < n {
			i++
			if value, err := entries.GetIndex(i); err == nil && value != nil {
				s += " => " + c.formatValueQuotedWithDepth(value, depth)
			}
		}
		parts = append(parts, s)
	}
	if more.Number() > 0 {
		if s, ok := c.inspectCall("more", more); ok {
			parts = append(parts, s)
		}
	}
	parts = append(parts, c.formatProperties(v, names, depth)...)
	return c.reduce(parts, name+" {", "}", depth, ""), true
}

// propertyNames lists the keys inspect prints for v: its own enumerable string keys, then its
// enumerable symbols.
func (c *Console) propertyNames(v *v8.Value) []*v8.Value {
	return c.keyList(c.inspectValue("keys", v))
}

// formatView prints a typed array or Buffer with inspect's view, its keys after its elements.
// It reports false for anything else.
func (c *Console) formatView(v *v8.Value, depth int) (string, bool) {
	// The elements are read first: formatting a key may change or detach them, and Node shows
	// them as they were.
	start := c.inspectValue("viewStart", v, c.integer(c.level(depth)))
	// The snapshot, and what's read from it, are made anew for each value printed, so their
	// handles are released once it's printed.
	defer start.Release()
	if start == nil || !start.IsObject() {
		return "", false
	}
	shot, err := start.Get("shot")
	defer shot.Release()
	if err != nil || shot == nil {
		return "", false
	}
	keys, _ := start.Get("keys")
	defer keys.Release()
	// A Buffer is printed whole even past the depth limit, so there its keys, which may hold
	// the Buffer itself, are left out to bound the recursion.
	if keys != nil && keys.IsArray() && keys.ArrayLength() > 0 && depth > 0 {
		// Before the fields, which set the level of entries being formatted to their own.
		c.enter(depth)
		list := c.keyList(keys)
		fields, ok := c.stringArray(c.formatProperties(v, list, depth))
		releaseAll(list)
		if !ok {
			return "", false
		}
		defer fields.Release()
		// Done with its entries, so it's left here, its <ref *N> going first.
		return c.inspectCall("viewEnd", shot, c.integer(c.level(depth)), fields, c.refArg(c.leave()))
	}
	return c.inspectCall("viewEnd", shot, c.integer(c.level(depth)))
}

// releaseAll releases the handles of values, which the caller is done with.
func releaseAll(values []*v8.Value) {
	for _, v := range values {
		v.Release()
	}
}

// nonIndexKeys lists v's own enumerable keys other than array indices, found without walking
// its elements. The array holding them is released once read, as one is made per array printed.
func (c *Console) nonIndexKeys(v *v8.Value) []*v8.Value {
	extra, _ := v.GetOwnNonIndexKeys()
	keys := c.keyList(extra)
	extra.Release()
	return keys
}

// keyList is the keys in names, an array.
func (c *Console) keyList(names *v8.Value) []*v8.Value {
	if names == nil || !names.IsArray() {
		return nil
	}
	keys := make([]*v8.Value, 0, names.ArrayLength())
	for i := 0; i < names.ArrayLength(); i++ {
		if keyVal, err := names.GetIndex(i); err == nil && keyVal != nil {
			keys = append(keys, keyVal)
		}
	}
	return keys
}

// formatProperties formats the properties names of v, an object at depth, as key: value.
// Accessors aren't called.
func (c *Console) formatProperties(v *v8.Value, names []*v8.Value, depth int) []string {
	parts := make([]string, 0, len(names))
	for _, keyVal := range names {
		if part, ok := c.formatField(v, keyVal, depth); ok {
			parts = append(parts, part)
		}
	}
	return parts
}

// formatBinary prints an ArrayBuffer or DataView: the entries and keys inspect's binary
// describes for it, then its own keys. It reports false for anything else.
func (c *Console) formatBinary(v *v8.Value, depth int) (string, bool) {
	bin := c.inspectValue("binary", v, c.integer(c.level(depth)))
	if bin == nil || !bin.IsObject() {
		return "", false
	}
	nameVal, err := bin.Get("name")
	if err != nil || nameVal == nil {
		return "", false
	}
	name := nameVal.String()
	if depth <= 0 {
		return "[" + name + "]", true
	}
	c.enter(depth)

	var parts []string
	if entries, err := bin.Get("entries"); err == nil && entries != nil && entries.IsArray() {
		for i := 0; i < entries.ArrayLength(); i++ {
			if entry, err := entries.GetIndex(i); err == nil && entry != nil {
				parts = append(parts, entry.String())
			}
		}
	}
	if keys, err := bin.Get("keys"); err == nil && keys != nil && keys.IsArray() {
		for i := 0; i < keys.ArrayLength(); i++ {
			if keyVal, err := keys.GetIndex(i); err == nil && keyVal != nil {
				if part, ok := c.formatField(v, keyVal, depth); ok {
					parts = append(parts, part)
				}
			}
		}
	}
	parts = append(parts, c.formatProperties(v, c.propertyNames(v), depth)...)
	return c.reduce(parts, name+" {", "}", depth, ""), true
}

// formatField formats the key keyVal of v, an object at depth, as inspect's field describes it,
// which leaves accessors uncalled and gives a label for them instead.
func (c *Console) formatField(v, keyVal *v8.Value, depth int) (string, bool) {
	f := c.inspectValue("field", v, keyVal)
	if f == nil || !f.IsObject() {
		return "", false
	}
	name, err := f.Get("name")
	if err != nil || name == nil {
		return "", false
	}
	if label, err := f.Get("label"); err == nil && label != nil && label.IsString() {
		return name.String() + ": " + label.String(), true
	}
	val, err := f.Get("value")
	if err != nil || val == nil {
		return "", false
	}
	return name.String() + ": " + c.formatValueQuotedWithDepth(val, depth), true
}

// integer makes a JavaScript number to pass to console_inspect.js.
func (c *Console) integer(n int) *v8.Value {
	if c.ctx == nil {
		return nil
	}
	return c.ctx.NewInteger(int64(n))
}

// boolean makes a JavaScript boolean to pass to console_inspect.js.
func (c *Console) boolean(b bool) *v8.Value {
	if c.ctx == nil {
		return nil
	}
	return c.ctx.NewBoolean(b)
}

// enter tells inspect that the entries of an object at depth are about to be formatted, so
// that reduce knows how many levels of objects the values holding it hold.
func (c *Console) enter(depth int) {
	if lvl := c.integer(c.level(depth)); lvl != nil {
		c.inspectValue("enter", lvl)
	}
}

// reduce lays out parts of a value at depth between open and close with inspect's reduce: on
// one line when they fit, otherwise one per line. base, like an Error's stack, goes before open.
// It lays out the object visited last, which is done with its entries, so it leaves it, putting
// its <ref *N> first.
func (c *Console) reduce(parts []string, open, close string, depth int, base string) string {
	ref := c.leave()
	if c.ctx != nil {
		openVal, err1 := c.ctx.NewString(open)
		closeVal, err2 := c.ctx.NewString(close)
		baseVal, err3 := c.ctx.NewString(base)
		if err1 == nil && err2 == nil && err3 == nil {
			if s, ok := c.reduceJS("reduce", parts, openVal, closeVal, c.integer(c.level(depth)), baseVal, c.refArg(ref)); ok {
				return s
			}
		}
	}
	if base != "" {
		open = base + " " + open
	}
	return withRef(ref, multilineBraces(open, close, parts))
}

// track starts printing v, an object, with inspect's tracker. When v is being printed already,
// it answers [Circular *N] and a nil done. Otherwise done finishes printing v, unless reduce
// already has; the caller defers it.
func (c *Console) track(v *v8.Value) (circular string, done func()) {
	if s, ok := c.inspectCall("visit", v); ok {
		return s, nil
	}
	c.tracked++
	mine := c.tracked
	return "", func() {
		if c.tracked == mine {
			c.leave()
		}
	}
}

// leave finishes printing the object tracked last, answering its <ref *N> when it held itself.
func (c *Console) leave() *v8.Value {
	c.tracked--
	return c.inspectValue("leave")
}

// refArg is ref to pass to reduce: a <ref *N>, or empty when there's none.
func (c *Console) refArg(ref *v8.Value) *v8.Value {
	if ref != nil && ref.IsString() {
		return ref
	}
	empty, _ := c.ctx.NewString("")
	return empty
}

// withRef puts ref, a <ref *N> or empty, before s.
func withRef(ref *v8.Value, s string) string {
	if ref == nil || !ref.IsString() || ref.String() == "" {
		return s
	}
	return ref.String() + " " + s
}

// reduceJS calls the console_inspect.js function name with parts as an array, followed by args.
func (c *Console) reduceJS(name string, parts []string, args ...*v8.Value) (string, bool) {
	arr, ok := c.stringArray(parts)
	if !ok {
		return "", false
	}
	defer arr.Release()
	return c.inspectCall(name, append([]*v8.Value{arr}, args...)...)
}

// stringArray makes a JavaScript array of parts to pass to console_inspect.js.
func (c *Console) stringArray(parts []string) (*v8.Value, bool) {
	if c.ctx == nil {
		return nil, false
	}
	arr, err := c.ctx.NewArray(len(parts))
	if err != nil {
		return nil, false
	}
	// Each string's handle is released once it's in the array, which holds it from then on.
	for i, part := range parts {
		s, err := c.ctx.NewString(part)
		if err != nil {
			arr.Release()
			return nil, false
		}
		failed := arr.SetIndex(i, s) != nil
		s.Release()
		if failed {
			arr.Release()
			return nil, false
		}
	}
	return arr, true
}

// assertFunc implements runtime.assert.
func (c *Console) assertFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) == 0 {
		return nil
	}

	if !args[0].Boolean() {
		parts := []string{"Assertion failed:"}
		for i := 1; i < len(args); i++ {
			parts = append(parts, c.formatValue(args[i]))
		}
		if len(parts) == 1 {
			parts = append(parts, "runtime.assert")
		}
		c.out().Error(strings.Join(parts, " "))
	}
	return nil
}

// clearFunc implements runtime.clear.
func (c *Console) clearFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	c.Writer().Clear()
	return nil
}

// countFunc implements runtime.count.
func (c *Console) countFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	label := "default"
	if len(info.Args()) > 0 {
		label = c.text(info.Args()[0])
	}

	c.counts[label]++
	c.out().Log(fmt.Sprintf("%s: %s", label, c.Formatter().FormatValue(c.counts[label], runtime.TypeNumber)))
	return nil
}

// countResetFunc implements runtime.countReset.
func (c *Console) countResetFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	label := "default"
	if len(info.Args()) > 0 {
		label = c.text(info.Args()[0])
	}

	if _, exists := c.counts[label]; exists {
		delete(c.counts, label)
	} else {
		c.out().Warn(fmt.Sprintf("Warning: Count for '%s' does not exist", label))
	}
	return nil
}

// timeFunc implements runtime.time.
func (c *Console) timeFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	label := "default"
	if len(info.Args()) > 0 {
		label = c.text(info.Args()[0])
	}

	if _, exists := c.timers[label]; exists {
		c.out().Warn(fmt.Sprintf("Warning: Label '%s' already exists for runtime.time()", label))
		return nil
	}

	c.timers[label] = time.Now()
	return nil
}

// timeEndFunc implements runtime.timeEnd.
func (c *Console) timeEndFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	label := "default"
	if len(info.Args()) > 0 {
		label = c.text(info.Args()[0])
	}

	start, exists := c.timers[label]
	if !exists {
		c.out().Warn(fmt.Sprintf("Warning: No such label '%s' for runtime.timeEnd()", label))
		return nil
	}

	elapsed := time.Since(start)
	delete(c.timers, label)
	c.out().Log(fmt.Sprintf("%s: %sms", label, c.Formatter().FormatValue(elapsed.Milliseconds(), runtime.TypeNumber)))
	return nil
}

// timeLogFunc implements runtime.timeLog.
func (c *Console) timeLogFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	label := "default"
	if len(args) > 0 {
		label = c.text(args[0])
	}

	start, exists := c.timers[label]
	if !exists {
		c.out().Warn(fmt.Sprintf("Warning: No such label '%s' for runtime.timeLog()", label))
		return nil
	}

	elapsed := time.Since(start)
	parts := []string{fmt.Sprintf("%s: %sms", label, c.Formatter().FormatValue(elapsed.Milliseconds(), runtime.TypeNumber))}
	for i := 1; i < len(args); i++ {
		parts = append(parts, c.formatValue(args[i]))
	}
	c.out().Log(strings.Join(parts, " "))
	return nil
}

// traceFunc implements runtime.trace.
func (c *Console) traceFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	indent := strings.Repeat("  ", c.groupDepth)
	parts := []string{"Trace:"}
	for _, arg := range args {
		parts = append(parts, c.formatValue(arg))
	}
	c.out().Error(indent + strings.Join(parts, " "))
	// Note: In a full implementation, we'd capture the JS stack trace here
	return nil
}

// tableFunc implements runtime.table.
func (c *Console) tableFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) == 0 {
		return nil
	}

	data := args[0]
	indent := strings.Repeat("  ", c.groupDepth)

	// Handle arrays of primitives
	if data.IsArray() {
		length := data.ArrayLength()
		if length == 0 {
			c.out().Log(indent + "┌─────────┬────────┐")
			c.out().Log(indent + "│ (index) │ Values │")
			c.out().Log(indent + "├─────────┼────────┤")
			c.out().Log(indent + "└─────────┴────────┘")
			return nil
		}

		// Collect values and determine max widths
		values := make([]string, length)
		maxIdxWidth := 7 // "(index)"
		maxValWidth := 6 // "Values"

		for i := 0; i < length; i++ {
			elem, err := data.GetIndex(i)
			if err != nil || elem == nil {
				values[i] = c.Formatter().FormatValue("undefined", runtime.TypeUndefined)
			} else {
				values[i] = c.formatValueQuoted(elem)
			}
			idxStr := fmt.Sprintf("%d", i)
			// Need to strip ANSI codes for width calculation
			plainVal := stripAnsi(values[i])
			if len(idxStr) > maxIdxWidth {
				maxIdxWidth = len(idxStr)
			}
			if len(plainVal) > maxValWidth {
				maxValWidth = len(plainVal)
			}
		}

		// Print table
		c.out().Log(fmt.Sprintf("%s┌─%s─┬─%s─┐", indent, strings.Repeat("─", maxIdxWidth), strings.Repeat("─", maxValWidth)))
		c.out().Log(fmt.Sprintf("%s│ %s │ %s │", indent, padRight("(index)", maxIdxWidth), padRight("Values", maxValWidth)))
		c.out().Log(fmt.Sprintf("%s├─%s─┼─%s─┤", indent, strings.Repeat("─", maxIdxWidth), strings.Repeat("─", maxValWidth)))

		for i, val := range values {
			idxStr := c.Formatter().FormatValue(i, runtime.TypeNumber)
			plainIdx := stripAnsi(idxStr)
			plainVal := stripAnsi(val)
			// Pad based on plain text width
			idxPadded := idxStr + strings.Repeat(" ", maxIdxWidth-len(plainIdx))
			valPadded := val + strings.Repeat(" ", maxValWidth-len(plainVal))
			c.out().Log(fmt.Sprintf("%s│ %s │ %s │", indent, idxPadded, valPadded))
		}

		c.out().Log(fmt.Sprintf("%s└─%s─┴─%s─┘", indent, strings.Repeat("─", maxIdxWidth), strings.Repeat("─", maxValWidth)))
		return nil
	}

	// For objects, just use a formatted output
	c.out().Log(indent + c.formatValue(data))
	return nil
}

// dirFunc implements runtime.dir.
func (c *Console) dirFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	if len(args) == 0 {
		return nil
	}

	// console.dir quotes a top-level string, as util.inspect does.
	c.out().Log(c.indent(c.formatValueQuotedWithDepth(args[0], topDepth+1)))
	return nil
}

// groupFunc implements runtime.group.
func (c *Console) groupFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	args := info.Args()
	indent := strings.Repeat("  ", c.groupDepth)

	if len(args) > 0 {
		parts := make([]string, len(args))
		for i, arg := range args {
			parts[i] = c.formatValue(arg)
		}
		c.out().Log(indent + strings.Join(parts, " "))
	}

	c.groupDepth++
	return nil
}

// groupEndFunc implements runtime.groupEnd.
func (c *Console) groupEndFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	if c.groupDepth > 0 {
		c.groupDepth--
	}
	return nil
}

// noopFunc is a no-op stub for unimplemented console methods.
func (c *Console) noopFunc(info *v8.FunctionCallbackInfo) *v8.Value {
	return nil
}

// padRight pads a string to the right with spaces.
func padRight(s string, width int) string {
	if len(s) >= width {
		return s
	}
	return s + strings.Repeat(" ", width-len(s))
}

// stripAnsi removes ANSI escape codes from a string.
func stripAnsi(s string) string {
	var result strings.Builder
	inEscape := false
	for _, r := range s {
		if r == '\033' {
			inEscape = true
			continue
		}
		if inEscape {
			if r == 'm' {
				inEscape = false
			}
			continue
		}
		result.WriteRune(r)
	}
	return result.String()
}
