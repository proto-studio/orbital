// Orbital - A V8 JavaScript runtime for Go
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"time"

	"github.com/chzyer/readline"
	"golang.org/x/term"
	"proto.zip/studio/orbital/internal/v8dist"
	"proto.zip/studio/orbital/pkg/nodejs"
	"proto.zip/studio/orbital/pkg/nodejs/esm"
	"proto.zip/studio/orbital/pkg/runtime"
	"proto.zip/studio/orbital/pkg/v8"
)

// orbitalVersion is the module version the Release workflow records, without its "v".
var orbitalVersion = strings.TrimPrefix(v8dist.ModuleVersion, "v")

// Global config
var documentRoot string
var sandboxMode bool
var processTitle string
var silenceWarnings bool
var unhandledRejections string // --unhandled-rejections=<mode>
var requireModules []string
var importModules []string // --import <module> (ESM-preloaded before the entry)
var inputType string       // "module" or "commonjs"
var executionTimeout time.Duration

// Network permissions (Deno-style)
var allowNet bool          // --allow-net with no value
var allowNetHosts []string // --allow-net=host:port,...
var denyNetHosts []string  // --deny-net=host:port,...

func main() {
	// Pin the main goroutine to the main OS thread so the primary V8 isolate is
	// always entered from a single, stable native stack (V8 isolates are entered
	// from one thread at a time). Go's GC runs normally; nothing here or in
	// pkg/v8 disables or throttles it.
	goruntime.LockOSThread()

	args := os.Args[1:]

	// NODE_OPTIONS: checked as Node checks it; the options Orbital implements are
	// injected before the user's args so the normal flag parser handles them,
	// matching Node's "NODE_OPTIONS then argv" ordering.
	args = append(nodeOptionArgs(), args...)

	// Parse flags
	var evalCode string
	var printCode string
	var checkOnly bool
	var forceInteractive bool
	var scriptFile string
	var scriptArgs []string

	for i := 0; i < len(args); i++ {
		arg := args[i]

		// Once we have a script file, remaining args are script args
		if scriptFile != "" {
			scriptArgs = append(scriptArgs, arg)
			continue
		}

		// Handle --flag=value style
		if strings.HasPrefix(arg, "--") && strings.Contains(arg, "=") {
			parts := strings.SplitN(arg, "=", 2)
			arg = parts[0]
			args = append(args[:i+1], append([]string{parts[1]}, args[i+1:]...)...)
		}

		switch arg {
		case "-e", "--eval":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: -e requires an argument")
				os.Exit(1)
			}
			i++
			evalCode = args[i]
		case "-p", "--print":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: -p requires an argument")
				os.Exit(1)
			}
			i++
			printCode = args[i]
		case "-c", "--check":
			checkOnly = true
		case "-i", "--interactive":
			forceInteractive = true
		case "-r", "--require":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: -r requires a module path")
				os.Exit(1)
			}
			i++
			requireModules = append(requireModules, args[i])
		case "--import":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: --import requires a module path")
				os.Exit(1)
			}
			i++
			importModules = append(importModules, args[i])
		case "--root":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: --root requires a directory path")
				os.Exit(1)
			}
			i++
			documentRoot = args[i]
		case "-s", "--sandbox":
			sandboxMode = true
		case "--input-type":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: --input-type requires 'module' or 'commonjs'")
				os.Exit(1)
			}
			i++
			inputType = args[i]
			if inputType != "module" && inputType != "commonjs" {
				fmt.Fprintln(os.Stderr, "Error: --input-type must be 'module' or 'commonjs'")
				os.Exit(1)
			}
		case "--title":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: --title requires a string")
				os.Exit(1)
			}
			i++
			processTitle = args[i]
		case "--timeout":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "Error: --timeout requires a duration (e.g., 30s, 5m)")
				os.Exit(1)
			}
			i++
			var err error
			executionTimeout, err = time.ParseDuration(args[i])
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: invalid timeout duration: %v\n", err)
				os.Exit(1)
			}
		case "--no-warnings":
			silenceWarnings = true
		case "--unhandled-rejections":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "orbital: --unhandled-rejections requires an argument")
				os.Exit(9)
			}
			i++
			unhandledRejections = args[i]
			if !slices.Contains(runtime.UnhandledRejectionModes, unhandledRejections) {
				// Node's wording and exit code for a bad option value.
				fmt.Fprintln(os.Stderr, "orbital: invalid value for --unhandled-rejections")
				os.Exit(9)
			}
		case "-N", "--allow-net":
			// Deno-style: --allow-net or --allow-net=host:port,host2
			// Check if there's a value (either next arg or already split by =)
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				allowNetHosts = append(allowNetHosts, strings.Split(args[i], ",")...)
			} else {
				allowNet = true // Allow all network access
			}
		case "--deny-net":
			// Deno-style: --deny-net or --deny-net=host:port,host2
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				denyNetHosts = append(denyNetHosts, strings.Split(args[i], ",")...)
			} else {
				// --deny-net with no value means deny all
				denyNetHosts = append(denyNetHosts, "*")
			}
		case "-h", "--help":
			printHelp()
			return
		case "-v", "--version":
			fmt.Printf("orbital v%s\n", orbitalVersion)
			return
		case "--":
			// Everything after -- is script args
			if i+1 < len(args) {
				scriptArgs = args[i+1:]
			}
			i = len(args) // Exit loop
		default:
			if strings.HasPrefix(arg, "-") {
				fmt.Fprintf(os.Stderr, "Error: unknown flag %s\n", arg)
				fmt.Fprintln(os.Stderr, "Use -h or --help for usage information")
				os.Exit(1)
			}
			scriptFile = arg
		}
	}

	// Like Node, the CLI runs code its user chose, so V8 gets all its optimizations. --sandbox
	// is for code the user doesn't trust, so there every loop keeps a way to be stopped.
	if !sandboxMode {
		if err := v8.AllowUnstoppableLoops(); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	}

	// Set runtime.argv for scripts
	setProcessArgv(scriptFile, scriptArgs)

	// Execute based on what was provided
	if printCode != "" {
		result, err := runCodeAndReturn(printCode, "[eval]")
		if err != nil {
			exitWithError(err)
		}
		if result != "" {
			fmt.Println(result)
		}
		return
	}

	if evalCode != "" {
		if err := runCode(evalCode, "[eval]"); err != nil {
			exitWithError(err)
		}
		if forceInteractive {
			repl()
		}
		return
	}

	if checkOnly {
		if scriptFile == "" {
			fmt.Fprintln(os.Stderr, "Error: -c requires a script file")
			os.Exit(1)
		}
		if err := checkSyntax(scriptFile); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if scriptFile != "" {
		if err := runFile(scriptFile); err != nil {
			exitWithError(err)
		}
		if forceInteractive {
			repl()
		}
		return
	}

	// No script - check stdin or start REPL
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		if err := runStdin(); err != nil {
			exitWithError(err)
		}
		if forceInteractive {
			repl()
		}
		return
	}

	repl()
}

// exitWithError ends the program for an error from running a script. An uncaught exception
// has already run the 'exit' listeners, and decided the exit code, the way Node does.
func exitWithError(err error) {
	var uncaught *runtime.UncaughtError
	if errors.As(err, &uncaught) {
		fmt.Fprint(os.Stderr, uncaught.Report())
		os.Exit(uncaught.ExitCode)
	}
	// process.exit() has already run the 'exit' listeners.
	var exit *runtime.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.Code)
	}
	// Node aborts when its heap runs out, which a shell reports as 134 (SIGABRT).
	var oom *runtime.OutOfMemoryError
	if errors.As(err, &oom) {
		fmt.Fprintln(os.Stderr, "FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory")
		os.Exit(134)
	}
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	os.Exit(1)
}

// setProcessArgv sets up runtime.argv values
var processArgv []string

func setProcessArgv(scriptFile string, scriptArgs []string) {
	processArgv = []string{"orbital"}
	if scriptFile != "" {
		processArgv = append(processArgv, scriptFile)
	}
	processArgv = append(processArgv, scriptArgs...)
}

// buildNetworkPolicy creates a NetworkPolicy from CLI flags (Deno-style).
func buildNetworkPolicy() (runtime.NetworkPolicy, error) {
	// Check for --deny-net with no hosts (deny all)
	for _, h := range denyNetHosts {
		if h == "*" {
			return runtime.NewDenyAllPolicy(), nil
		}
	}

	// If --allow-net with no hosts specified (allow all), but may have deny rules
	if allowNet && len(allowNetHosts) == 0 && len(denyNetHosts) == 0 {
		return runtime.NewAllowAllPolicy(), nil
	}

	// Build a rule-based policy
	policy := runtime.NewRuleBasedPolicy()

	// Deny rules take precedence - add them first
	for _, hostSpec := range denyNetHosts {
		host, port := parseHostPort(hostSpec)
		ports := []string{"*"}
		if port != "" {
			ports = []string{port}
		}
		policy.AddRule(&runtime.NetworkRule{
			Action:      runtime.ActionDeny,
			Protocol:    runtime.ProtocolAny,
			Direction:   runtime.DirectionAny,
			Ports:       ports,
			Hosts:       []string{host},
			Description: fmt.Sprintf("deny %s", hostSpec),
		})
	}

	// Add allow rules
	if allowNet {
		// --allow-net without specific hosts means allow all (after deny rules)
		policy.DefaultAction = runtime.ActionAllow
	} else if len(allowNetHosts) > 0 {
		// Allow only specific hosts
		for _, hostSpec := range allowNetHosts {
			host, port := parseHostPort(hostSpec)
			ports := []string{"*"}
			if port != "" {
				ports = []string{port}
			}
			policy.AddRule(&runtime.NetworkRule{
				Action:      runtime.ActionAllow,
				Protocol:    runtime.ProtocolAny,
				Direction:   runtime.DirectionAny,
				Ports:       ports,
				Hosts:       []string{host},
				Description: fmt.Sprintf("allow %s", hostSpec),
			})
		}
		// Default is deny if specific hosts are listed
		policy.DefaultAction = runtime.ActionDeny
	}

	return policy, nil
}

// parseHostPort splits a host:port string into host and port parts.
func parseHostPort(hostSpec string) (host, port string) {
	hostSpec = strings.TrimSpace(hostSpec)

	// Handle IPv6 addresses like [::1]:8080
	if strings.HasPrefix(hostSpec, "[") {
		if idx := strings.LastIndex(hostSpec, "]:"); idx != -1 {
			return hostSpec[:idx+1], hostSpec[idx+2:]
		}
		return strings.Trim(hostSpec, "[]"), ""
	}

	// Handle regular host:port
	if idx := strings.LastIndex(hostSpec, ":"); idx != -1 {
		// Make sure this isn't an IPv6 address without brackets
		if strings.Count(hostSpec, ":") == 1 {
			return hostSpec[:idx], hostSpec[idx+1:]
		}
	}

	return hostSpec, ""
}

func printHelp() {
	fmt.Printf(`Orbital - JavaScript runtime powered by V8 and Go (v%s)

Usage: orbital [options] [script.js] [arguments]

Options (Node.js compatible):
  -e, --eval <code>       Evaluate JavaScript code
  -p, --print <code>      Evaluate and print result
  -c, --check             Syntax check without executing
  -i, --interactive       Start REPL after script/stdin
  -r, --require <module>  Preload CommonJS module at startup (can be repeated)
  --import <module>       Preload ES module before the entry (can be repeated);
                          use for ESM loader hooks (module.register)
  --input-type=<type>     Set input type for stdin: 'module' or 'commonjs'
  -h, --help              Show this help message
  -v, --version           Show version number

Sandbox Options:
  --root <dir>            Sandbox filesystem to this directory
  -s, --sandbox           Full sandbox mode (fake system info, no network)
  --timeout <duration>    Execution timeout (e.g., 30s, 5m)
  --title <title>         Set runtime.title
  --no-warnings           Silence warnings
  --unhandled-rejections=<mode>
                          What an unhandled rejection does: throw (default),
                          strict, warn, none or warn-with-error-code

Network Permissions (Deno-style):
  -N, --allow-net         Allow all network access
  --allow-net=<hosts>     Allow network to specific hosts (comma-separated)
  --deny-net              Deny all network access
  --deny-net=<hosts>      Deny network to specific hosts (comma-separated)

  Host format: hostname, hostname:port, IP, IP:port, or CIDR (e.g., 10.0.0.0/8)
  Deny rules take precedence over allow rules.

Examples:
  orbital script.js                   Run a JavaScript file
  orbital -e "runtime.log(1+1)"       Evaluate code
  orbital -p "1+1"                    Evaluate and print: 2
  orbital -c script.js                Check syntax only
  orbital -i script.js                Run script then start REPL
  orbital -r ./setup.js script.js     Preload setup.js before script
  orbital --root ./sandbox script.js  Run with sandboxed filesystem
  orbital -s --root ./sandbox app.js  Full sandbox (fs + system info)
  orbital --timeout 30s script.js     Kill after 30 seconds
  echo "runtime.log(1)" | orbital     Read from stdin
  orbital                             Start REPL

Network Permission Examples (Deno-compatible):
  orbital --allow-net script.js                    Allow all network access
  orbital --deny-net script.js                     Block all network access
  orbital --allow-net=example.com script.js        Allow only example.com
  orbital --allow-net=example.com:443 script.js    Allow only example.com on port 443
  orbital --allow-net --deny-net=10.0.0.0/8 s.js   Allow all except private network
  orbital -N script.js                             Short form: allow all network

Environment Variables:
  NODE_OPTIONS                      Options as Node reads them (-r, --import, --title,
                                    --input-type and --no-warnings take effect)
  NODE_PATH                         Additional module search paths
  NODE_REPL_HISTORY                 Path to REPL history file
`, orbitalVersion)
}

// esmLoader is the global ESM module loader (initialized after runtime creation)
var esmLoader *esm.ESM

// nodeOptionArgs reads NODE_OPTIONS the way Node 20.18.1 does and returns the
// options Orbital implements (--require/-r, --import, --title, --input-type,
// --[no-]warnings) as argv tokens. Like Node, it exits with code 9 for an option
// Node doesn't allow there or a malformed value; other options Node allows are
// accepted without effect.
func nodeOptionArgs() []string {
	opts := os.Getenv("NODE_OPTIONS")
	if opts == "" {
		return nil
	}
	parsed, err := parseNodeOptions(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", filepath.Base(os.Args[0]), err)
		os.Exit(9)
	}
	return parsed.args()
}

func createRuntime() (*runtime.Runtime, error) {
	cfg := runtime.DefaultConfig()
	// Scripts reach the host's standard streams, files, environment, system details, DNS and processes, as
	// in Node. The library defaults refuse all of them. Sockets and HTTP are set below.
	cfg.Stdin, cfg.Stdout, cfg.Stderr = os.Stdin, os.Stdout, os.Stderr
	cfg.Filesystem = runtime.NewLocalFilesystem("")
	cfg.SystemInfo = runtime.NewRealSystemInfo()
	cfg.Environment = runtime.NewRealEnvironment()
	cfg.DNSResolver = runtime.NewRealResolver()
	cfg.ProcessSpawner = runtime.NewRealProcessSpawner()
	// process.kill() signals any process, as in Node. The library default refuses it.
	cfg.ProcessSignaler = runtime.NewRealProcessSignaler()
	// Work waiting for the thread pool queues without limit, as in Node. The library
	// default makes it wait for room instead.
	cfg.ThreadPoolQueueSize = -1
	// Scripts start as many workers and loader hooks as they like, as in Node. The
	// library default allows none.
	cfg.MaxWorkers = -1
	// Scripts open as many sockets and files as the OS allows, as in Node. The library
	// default allows none.
	cfg.MaxOpenSockets = -1
	cfg.MaxOpenFiles = -1
	cfg.UnhandledRejections = unhandledRejections
	cfg.NoWarnings = silenceWarnings

	// Set up filesystem with optional sandboxing
	if documentRoot != "" {
		cfg.Filesystem = runtime.NewLocalFilesystem(documentRoot)
		cfg.DocumentRoot = documentRoot
	}

	// Set up execution timeout
	if executionTimeout > 0 {
		cfg.Timeout = executionTimeout
	}

	// Set up system info sandboxing
	if sandboxMode {
		cfg.SystemInfo = runtime.NewSandboxedSystemInfo(nil)
		cfg.HTTPClient = runtime.NewNoOpHTTPClient()
		cfg.Environment = runtime.NewSandboxedEnvironmentWithDefaults()
		cfg.DNSResolver = runtime.NewSandboxedResolver()
		cfg.SocketFactory = runtime.NewNoOpSocketFactory()
		cfg.ProcessSpawner = runtime.NewNoOpProcessSpawner()
		cfg.ProcessSignaler = runtime.NewNoOpProcessSignaler()
	}

	// As in Node, scripts can use the descriptors the process has, as with
	// server.listen({ fd }) under systemd socket activation or new net.Socket({ fd }).
	// Sandbox mode turns this off with the rest of networking.
	if cfg.SocketFactory == nil {
		factory := runtime.NewRealSocketFactory()
		factory.AllowAllInheritedDescriptors()
		cfg.SocketFactory = factory
	}
	// fetch, node:http and node:https use the real network, as in Node. Sandbox mode
	// set a client that refuses them.
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = runtime.NewRealHTTPClient()
	}

	// Set up network policy (Deno-style --allow-net / --deny-net)
	if allowNet || len(allowNetHosts) > 0 || len(denyNetHosts) > 0 {
		policy, err := buildNetworkPolicy()
		if err != nil {
			return nil, fmt.Errorf("invalid network policy: %w", err)
		}

		// Apply policy to socket factory
		// Only wrap if not already a NoOp factory (sandbox mode takes precedence)
		if _, isNoOp := cfg.SocketFactory.(*runtime.NoOpSocketFactory); !isNoOp {
			cfg.SocketFactory = runtime.NewFilteredSocketFactory(cfg.SocketFactory, policy)
		}

		// Apply policy to HTTP client
		// Only wrap if not already a NoOp client
		if _, isNoOp := cfg.HTTPClient.(*runtime.NoOpHTTPClient); !isNoOp {
			cfg.HTTPClient = runtime.NewFilteredHTTPClient(cfg.HTTPClient, policy)
		}
	}

	inst, err := nodejs.New(cfg)
	if err != nil {
		return nil, err
	}
	esmLoader = inst.ESM

	// --title, for every way of running code.
	if processTitle != "" {
		quoted, _ := json.Marshal(processTitle)
		if _, err := inst.Runtime.RunScript("process.title = "+string(quoted)+";", "[title]"); err != nil {
			// Non-fatal
			if !silenceWarnings {
				fmt.Fprintf(os.Stderr, "Warning: failed to set process.title: %v\n", err)
			}
		}
	}
	return inst.Runtime, nil
}

func runFile(filename string) error {
	// If document root is set, resolve filename relative to it
	resolvedPath := filename
	if documentRoot != "" && !filepath.IsAbs(filename) {
		resolvedPath = filepath.Join(documentRoot, filename)
	}

	// Get absolute path for file reading
	absPath, err := filepath.Abs(resolvedPath)
	if err != nil {
		absPath = resolvedPath
	}

	// Compute the path to expose to JS (__filename, __dirname)
	// If document root is set, make paths relative to it
	jsFilename := absPath
	jsDirname := filepath.Dir(absPath)

	if documentRoot != "" {
		absRoot, err := filepath.Abs(documentRoot)
		if err == nil {
			// Strip the root prefix to get the sandboxed path
			if strings.HasPrefix(absPath, absRoot) {
				relPath := strings.TrimPrefix(absPath, absRoot)
				if relPath == "" {
					relPath = "/"
				} else if !strings.HasPrefix(relPath, "/") {
					relPath = "/" + relPath
				}
				jsFilename = relPath
				jsDirname = filepath.Dir(relPath)
				if jsDirname == "." {
					jsDirname = "/"
				}
			}
		}
	}

	// Route ES module and TypeScript entries through the ESM loader. .mjs/.mts
	// are always ESM; .ts/.cts entries also go through the loader so registered
	// hooks (e.g. ts-blank-space via --import) can strip types.
	if strings.HasSuffix(filename, ".mjs") ||
		strings.HasSuffix(filename, ".mts") ||
		strings.HasSuffix(filename, ".ts") ||
		strings.HasSuffix(filename, ".cts") {
		return runESModule(absPath)
	}

	source, err := os.ReadFile(resolvedPath)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	// Name the script by its absolute path (as JavaScript sees it, like __filename),
	// as Node does. V8 hands that name to import() as the referrer, so the entry's
	// import() calls resolve relative to the entry file rather than the working
	// directory.
	return runCodeWithPath(string(source), jsFilename, jsFilename, jsDirname)
}

func runESModule(filename string) error {
	// If document root is set, resolve filename relative to it
	resolvedPath := filename
	if documentRoot != "" && !filepath.IsAbs(filename) {
		resolvedPath = filepath.Join(documentRoot, filename)
	}

	// Get absolute path
	absPath, err := filepath.Abs(resolvedPath)
	if err != nil {
		absPath = resolvedPath
	}

	rt, err := createRuntime()
	if err != nil {
		return err
	}
	defer rt.Dispose()

	// Preload -r modules, as for a CommonJS entry.
	for _, mod := range requireModules {
		requireCode := fmt.Sprintf("require(%q);", mod)
		if _, err := rt.RunScript(requireCode, "[require]"); err != nil {
			if ended := rt.Ended(); ended != nil {
				return ended
			}
			return fmt.Errorf("failed to require %s: %w", mod, err)
		}
	}

	// Preload --import modules (e.g. loader-hook registrars) before the entry.
	for _, mod := range importModules {
		if err := esmLoader.Preload(mod); err != nil {
			if ended := rt.Ended(); ended != nil {
				return ended
			}
			if errors.Is(err, esm.ErrUnsettledTopLevelAwait) {
				exitUnsettled(rt)
			}
			if errors.Is(err, esm.ErrPreloadFailed) {
				// A listener handled the failure; like Node, end without the entry
				// ('beforeExit' still fires as the loop runs out).
				rt.RunEventLoop()
				if ended := rt.Ended(); ended != nil {
					return ended
				}
				finalizeExit(rt)
				return nil
			}
			return fmt.Errorf("--import %s: %w", mod, err)
		}
	}

	// Run the ES module. RunModuleFile surfaces top-level throws (including a
	// module that rejects during evaluation) as an error with the JS stack.
	_, err = esmLoader.RunModuleFile(absPath)
	if errors.Is(err, esm.ErrUnsettledTopLevelAwait) {
		exitUnsettled(rt)
	}
	if err != nil {
		return err
	}

	// Run any pending async operations
	rt.EventLoop().Run()
	if ended := rt.Ended(); ended != nil {
		return ended
	}

	finalizeExit(rt)
	return nil
}

func runStdin() error {
	source, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("failed to read stdin: %w", err)
	}

	// Check for ES module input type
	if inputType == "module" {
		return runESModuleSource(string(source), "[stdin]")
	}

	return runCode(string(source), "[stdin]")
}

// checkSyntax validates JavaScript syntax without executing
func checkSyntax(filename string) error {
	source, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	rt, err := createRuntime()
	if err != nil {
		return err
	}
	defer rt.Dispose()

	// Use V8's syntax check by wrapping in a function (doesn't execute)
	checkCode := fmt.Sprintf("(function(){\n%s\n})", string(source))
	_, err = rt.RunScript(checkCode, filename)
	if err != nil {
		return fmt.Errorf("syntax error: %w", err)
	}

	fmt.Printf("Syntax OK: %s\n", filename)
	return nil
}

// runCodeAndReturn executes code and returns the result as a string
func runCodeAndReturn(source, origin string) (string, error) {
	rt, err := createRuntime()
	if err != nil {
		return "", err
	}
	defer rt.Dispose()

	// Preload required modules
	for _, mod := range requireModules {
		requireCode := fmt.Sprintf("require(%q);", mod)
		if _, err := rt.RunScript(requireCode, "[require]"); err != nil {
			// A preload can call process.exit, which ends the runtime with its code.
			if ended := rt.Ended(); ended != nil {
				return "", ended
			}
			return "", fmt.Errorf("failed to require %s: %w", mod, err)
		}
	}

	result, err := rt.Run(source, origin)
	if err != nil {
		return "", err
	}

	if result != nil && !result.IsUndefined() {
		return result.String(), nil
	}
	return "", nil
}

// runESModuleSource runs source code as an ES module
func runESModuleSource(source, origin string) error {
	rt, err := createRuntime()
	if err != nil {
		return err
	}
	defer rt.Dispose()

	// For stdin ES modules, we need to create a virtual module
	// This is a simplified approach - write to temp file and run
	tmpFile, err := os.CreateTemp("", "orbital-stdin-*.mjs")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.WriteString(source); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write temp file: %w", err)
	}
	tmpFile.Close()

	_, err = esmLoader.RunModuleFile(tmpFile.Name())
	if errors.Is(err, esm.ErrUnsettledTopLevelAwait) {
		exitUnsettled(rt)
	}
	if err != nil {
		return fmt.Errorf("module error: %w", err)
	}

	rt.EventLoop().Run()
	if ended := rt.Ended(); ended != nil {
		return ended
	}
	finalizeExit(rt)
	return nil
}

// emitExit emits the process 'exit' event once, as Node does at the end of a
// program, and returns process.exitCode, whether the program set it, and
// whether a listener threw. A listener that throws stops the emit and goes to 'uncaughtException'
// like any callback; if nothing handles it, or a listener calls process.exit,
// the program ends here with Node's report and code.
func emitExit(rt *runtime.Runtime) (code int, set, threw bool) {
	emit, err := rt.RunScript(`(function () {
		if (typeof process === 'undefined' || typeof process.emit !== 'function' || process._exiting) return true;
		process._exiting = true;
		process.emit('exit', Number(process.exitCode) || 0);
		return true;
	})`, "[exit]")
	if err == nil && emit != nil && emit.IsFunction() {
		// The function returns true unless a listener threw: a handled exception
		// leaves undefined, an unhandled one nil.
		res := rt.MakeCallback(emit, nil)
		threw = res == nil || !res.IsBoolean() || !res.Boolean()
	}
	if ended := rt.Ended(); ended != nil {
		exitWithError(ended)
	}
	// undefined when unset (null included); any number, negative ones too, when set.
	if v, err := rt.RunScript(`(typeof process === 'undefined' || process.exitCode == null) ? undefined : Number(process.exitCode)`, "[exit]"); err == nil && v != nil && !v.IsUndefined() {
		code, set = int(v.Integer()), true
	}
	return code, set, threw
}

// finalizeExit emits the process 'exit' event (so handlers such as the
// node:test summary run) and, if the script set a non-zero process.exitCode,
// exits the process with that code. This mirrors Node's behavior where a
// program's exit status reflects process.exitCode.
func finalizeExit(rt *runtime.Runtime) {
	if code, set, _ := emitExit(rt); set && code != 0 {
		rt.Dispose()
		os.Exit(code)
	}
}

// exitUnsettled ends the program as Node does when a module's top-level await
// never settles: the 'exit' listeners run, then the exit code is 13 unless the
// program set another (or a listener threw and a handler took it: 0).
func exitUnsettled(rt *runtime.Runtime) {
	code, set, threw := emitExit(rt)
	if !set {
		code = 13
		if threw {
			code = 0
		}
	}
	rt.Dispose()
	os.Exit(code)
}

func runCode(source, origin string) error {
	return runCodeWithPath(source, origin, "", "")
}

func runCodeWithPath(source, origin, filename, dirname string) error {
	rt, err := createRuntime()
	if err != nil {
		return err
	}
	defer rt.Dispose()

	// Set __filename and __dirname if provided
	if filename != "" && dirname != "" {
		setupCode := fmt.Sprintf(`
			globalThis.__filename = %q;
			globalThis.__dirname = %q;
			if (typeof module !== 'undefined') {
				module.filename = %q;
				module.id = %q;
			}
		`, filename, dirname, filename, filename)
		if _, err := rt.RunScript(setupCode, "path_setup.js"); err != nil {
			return fmt.Errorf("failed to set paths: %w", err)
		}
	}

	// Preload required modules
	for _, mod := range requireModules {
		requireCode := fmt.Sprintf("require(%q);", mod)
		if _, err := rt.RunScript(requireCode, "[require]"); err != nil {
			// A preload can call process.exit, which ends the runtime with its code.
			if ended := rt.Ended(); ended != nil {
				return ended
			}
			return fmt.Errorf("failed to require %s: %w", mod, err)
		}
	}

	// Preload --import modules (ESM; e.g. loader-hook registrars) before the
	// script runs, so their hooks apply to modules the script imports.
	for _, mod := range importModules {
		if err := esmLoader.Preload(mod); err != nil {
			if ended := rt.Ended(); ended != nil {
				return ended
			}
			if errors.Is(err, esm.ErrUnsettledTopLevelAwait) {
				exitUnsettled(rt)
			}
			if errors.Is(err, esm.ErrPreloadFailed) {
				// A listener handled the failure; like Node, end without the entry
				// ('beforeExit' still fires as the loop runs out).
				rt.RunEventLoop()
				if ended := rt.Ended(); ended != nil {
					return ended
				}
				finalizeExit(rt)
				return nil
			}
			return fmt.Errorf("--import %s: %w", mod, err)
		}
	}

	result, err := rt.Run(source, origin)
	if err != nil {
		return err
	}

	if result != nil && !result.IsUndefined() {
		// Don't print result for file execution, only in REPL
		_ = result
	}

	finalizeExit(rt)
	return nil
}

func repl() {
	fmt.Println("Orbital JavaScript Runtime v0.1.0")
	fmt.Println("Type .help for help, .exit to quit")
	fmt.Println()

	rt, err := createRuntime()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create runtime: %v\n", err)
		os.Exit(1)
	}
	defer rt.Dispose()

	// As in Node, an exception thrown later by something a line started ends that work, not
	// the session.
	if _, err := rt.RunScript(`process.on('uncaughtException', (e) => console.error('Uncaught', e));`, "repl_setup"); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to set up REPL: %v\n", err)
	}

	// Set up readline with history
	historyFile := filepath.Join(os.TempDir(), ".orbital_history")
	if home, err := os.UserHomeDir(); err == nil {
		historyFile = filepath.Join(home, ".orbital_history")
	}

	rl, err := readline.NewEx(&readline.Config{
		Prompt:            "> ",
		HistoryFile:       historyFile,
		HistoryLimit:      1000,
		InterruptPrompt:   "^C",
		EOFPrompt:         "exit",
		HistorySearchFold: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize readline: %v\n", err)
		os.Exit(1)
	}
	defer rl.Close()

	multiline := false
	var buffer strings.Builder

	for {
		if multiline {
			rl.SetPrompt("... ")
		} else {
			rl.SetPrompt("> ")
		}

		line, err := rl.Readline()
		if err != nil {
			if err == readline.ErrInterrupt {
				if multiline {
					// Cancel multiline input
					buffer.Reset()
					multiline = false
					fmt.Println()
					continue
				}
				// Double Ctrl+C to exit
				fmt.Println("(To exit, press Ctrl+C again or type .exit)")
				line2, err2 := rl.Readline()
				if err2 == readline.ErrInterrupt {
					return
				}
				if err2 == nil {
					line = line2
				} else {
					continue
				}
			} else if err == io.EOF {
				fmt.Println()
				return
			} else {
				continue
			}
		}

		// Handle REPL commands
		if !multiline && strings.HasPrefix(line, ".") {
			switch line {
			case ".exit":
				return
			case ".help":
				fmt.Println("REPL Commands:")
				fmt.Println("  .exit      Exit the REPL")
				fmt.Println("  .help      Show this help")
				fmt.Println("  .clear     Clear the current input")
				fmt.Println("  .history   Show command history")
				fmt.Println()
				fmt.Println("Keyboard Shortcuts:")
				fmt.Println("  Up/Down    Navigate history")
				fmt.Println("  Left/Right Move cursor")
				fmt.Println("  Home/End   Jump to start/end of line")
				fmt.Println("  Ctrl+A/E   Jump to start/end of line")
				fmt.Println("  Ctrl+W     Delete word backward")
				fmt.Println("  Ctrl+U     Delete to start of line")
				fmt.Println("  Ctrl+K     Delete to end of line")
				fmt.Println("  Ctrl+L     Clear screen")
				fmt.Println("  Ctrl+R     Search history")
				fmt.Println("  Ctrl+C     Cancel current input")
				fmt.Println("  Ctrl+D     Exit (on empty line)")
				continue
			case ".clear":
				buffer.Reset()
				multiline = false
				continue
			case ".history":
				// Read and display history
				if data, err := os.ReadFile(historyFile); err == nil {
					lines := strings.Split(string(data), "\n")
					for i, l := range lines {
						if l != "" {
							fmt.Printf("%4d  %s\n", i+1, l)
						}
					}
				}
				continue
			}
		}

		buffer.WriteString(line)
		buffer.WriteString("\n")

		// Try to execute
		code := buffer.String()

		// Check for incomplete input (very basic heuristic)
		if isIncomplete(code) {
			multiline = true
			continue
		}

		multiline = false
		buffer.Reset()

		// RunScript rather than Run: a line that throws just reports it, and the session
		// goes on.
		result, err := rt.RunScript(code, "repl")
		if exit := rt.ExitError(); exit != nil {
			os.Exit(exit.Code)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			continue
		}

		// Run any pending async operations
		rt.EventLoop().Run()
		if exit := rt.ExitError(); exit != nil {
			os.Exit(exit.Code)
		}

		if result != nil && !result.IsUndefined() {
			fmt.Println(result.String())
		}
	}
}

// isIncomplete checks if the code appears to be incomplete.
func isIncomplete(code string) bool {
	// Count braces, brackets, and parens
	var braces, brackets, parens int
	inString := false
	stringChar := byte(0)
	escaped := false

	for i := 0; i < len(code); i++ {
		c := code[i]

		if escaped {
			escaped = false
			continue
		}

		if c == '\\' && inString {
			escaped = true
			continue
		}

		if !inString {
			switch c {
			case '"', '\'', '`':
				inString = true
				stringChar = c
			case '{':
				braces++
			case '}':
				braces--
			case '[':
				brackets++
			case ']':
				brackets--
			case '(':
				parens++
			case ')':
				parens--
			}
		} else if c == stringChar {
			inString = false
		}
	}

	return braces > 0 || brackets > 0 || parens > 0 || inString
}
