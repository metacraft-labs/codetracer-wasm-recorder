package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/experimental/logging"
	"github.com/tetratelabs/wazero/experimental/sock"
	"github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/internal/stylus"
	internalsys "github.com/tetratelabs/wazero/internal/sys"
	"github.com/tetratelabs/wazero/internal/version"
	"github.com/tetratelabs/wazero/sys"
	"github.com/tetratelabs/wazero/tracewriter"
)

func main() {
	os.Exit(doMain(os.Stdout, os.Stderr))
}

// doMain is separated out for the purpose of unit testing.
func doMain(stdOut io.Writer, stdErr logging.Writer) int {
	flag.CommandLine.SetOutput(stdErr)

	var help bool
	flag.BoolVar(&help, "h", false, "Prints usage.")

	var showVersion bool
	flag.BoolVar(&showVersion, "version", false, "Prints version.")

	flag.Parse()

	if showVersion {
		fmt.Fprintln(stdOut, "wazero", version.GetWazeroVersion())
		return 0
	}

	if help || flag.NArg() == 0 {
		printUsage(stdErr)
		return 0
	}

	if flag.NArg() < 1 {
		fmt.Fprintln(stdErr, "missing path to wasm file")
		printUsage(stdErr)
		return 1
	}

	subCmd := flag.Arg(0)
	switch subCmd {
	case "compile":
		return doCompile(flag.Args()[1:], stdErr)
	case "run":
		return doRun(flag.Args()[1:], stdOut, stdErr)
	case "version":
		fmt.Fprintln(stdOut, version.GetWazeroVersion())
		return 0
	default:
		fmt.Fprintln(stdErr, "invalid command")
		printUsage(stdErr)
		return 1
	}
}

func doCompile(args []string, stdErr io.Writer) int {
	flags := flag.NewFlagSet("compile", flag.ExitOnError)
	flags.SetOutput(stdErr)

	var help bool
	flags.BoolVar(&help, "h", false, "Prints usage.")

	var count int
	var cpuProfile string
	var memProfile string
	if version.GetWazeroVersion() != version.Default {
		count = 1
	} else {
		flags.IntVar(&count, "count", 1,
			"Number of times to perform the compilation. This is useful to benchmark performance of the wazero compiler.")

		flags.StringVar(&cpuProfile, "cpuprofile", "",
			"Enables cpu profiling and writes the profile at the given path.")

		flags.StringVar(&memProfile, "memprofile", "",
			"Enables memory profiling and writes the profile at the given path.")
	}

	cacheDir := cacheDirFlag(flags)

	_ = flags.Parse(args)

	if help {
		printCompileUsage(stdErr, flags)
		return 0
	}

	if flags.NArg() < 1 {
		fmt.Fprintln(stdErr, "missing path to wasm file")
		printCompileUsage(stdErr, flags)
		return 1
	}

	if memProfile != "" {
		defer writeHeapProfile(stdErr, memProfile)
	}

	if cpuProfile != "" {
		stopCPUProfile := startCPUProfile(stdErr, cpuProfile)
		defer stopCPUProfile()
	}

	wasmPath := flags.Arg(0)

	wasm, err := os.ReadFile(wasmPath)
	if err != nil {
		fmt.Fprintf(stdErr, "error reading wasm binary: %v\n", err)
		return 1
	}

	c := wazero.NewRuntimeConfig()
	if rc, cache := maybeUseCacheDir(cacheDir, stdErr); rc != 0 {
		return rc
	} else if cache != nil {
		c = c.WithCompilationCache(cache)
	}

	ctx := context.Background()
	rt := wazero.NewRuntimeWithConfig(ctx, c)
	defer rt.Close(ctx)

	for count > 0 {
		compiledModule, err := rt.CompileModule(ctx, wasm)
		if err != nil {
			fmt.Fprintf(stdErr, "error compiling wasm binary: %v\n", err)
			return 1
		}
		if err := compiledModule.Close(ctx); err != nil {
			fmt.Fprintf(stdErr, "error releasing compiled module: %v\n", err)
			return 1
		}
		count--
	}
	return 0
}

func doRun(args []string, stdOut io.Writer, stdErr logging.Writer) int {
	flags := flag.NewFlagSet("run", flag.ExitOnError)
	flags.SetOutput(stdErr)

	var help bool
	flags.BoolVar(&help, "h", false, "Prints usage.")

	var useInterpreter bool
	flags.BoolVar(&useInterpreter, "interpreter", true,
		"Interprets WebAssembly modules instead of compiling them into native code.")

	var envs sliceFlag
	flags.Var(&envs, "env", "key=value pair of environment variable to expose to the binary. "+
		"Can be specified multiple times.")

	var envInherit bool
	flags.BoolVar(&envInherit, "env-inherit", false,
		"Inherits any environment variables from the calling process. "+
			"Variables specified with the <env> flag are appended to the inherited list.")

	var mounts sliceFlag
	flags.Var(&mounts, "mount",
		"Filesystem path to expose to the binary in the form of <path>[:<wasm path>][:ro]. "+
			"This may be specified multiple times. When <wasm path> is unset, <path> is used. "+
			"For example, -mount=/:/ or c:\\:/ makes the entire host volume writeable by wasm. "+
			"For read-only mounts, append the suffix ':ro'. "+
			"Note that the volume mount inherently allows the guest to escape the volume via relative path lookups like '../../'. "+
			"If that is not desired, use wazero as a library and implement a custom fs.FS.")

	var listens sliceFlag
	flags.Var(&listens, "listen",
		"Open a TCP socket on the specified address of the form <host:port>. "+
			"This may be specified multiple times. Host is optional, and port may be 0 to "+
			"indicate a random port.")

	var timeout time.Duration
	flags.DurationVar(&timeout, "timeout", 0*time.Second,
		"If a wasm binary runs longer than the given duration string, then exit abruptly. "+
			"The duration string is an unsigned sequence of decimal numbers, "+
			"each with optional fraction and a unit suffix, such as \"300ms\", \"1.5h\" or \"2h45m\". "+
			"Valid time units are \"ns\", \"us\" (or \"µs\"), \"ms\", \"s\", \"m\", \"h\". "+
			"If the duration is 0, the timeout is disabled. The default is disabled.")

	var hostlogging logScopesFlag
	flags.Var(&hostlogging, "hostlogging",
		"A comma-separated list of host function scopes to log to stderr. "+
			"This may be specified multiple times. Supported values: all,clock,filesystem,memory,proc,poll,random,sock")

	var cpuProfile string
	var memProfile string
	if version.GetWazeroVersion() == version.Default {
		flags.StringVar(&cpuProfile, "cpuprofile", "",
			"Enables cpu profiling and writes the profile at the given path.")

		flags.StringVar(&memProfile, "memprofile", "",
			"Enables memory profiling and writes the profile at the given path.")
	}

	// TODO: maybe better usage description?
	var stylusTracePath string
	flags.StringVar(&stylusTracePath, "stylus", "",
		"Imports the EVM hook functions and mocks their IO according the result of debug_traceTransaction in the path provided.")

	// Boundary-log replay (WASM-Instrumentation-Layer.md §6).  A browser
	// WASM recording is a *log of host interactions*, not a trace; the
	// full step-level trace is materialised offline by re-executing the
	// original module here, replaying the recorded host results in place
	// of the real host.  See internal/boundarylog for the model and the
	// input format.
	var boundaryLogPath string
	flags.StringVar(&boundaryLogPath, "boundary-log", "",
		"Re-executes the module against a recorded boundary log, replaying the "+
			"recorded host results in place of a live host, and materialises a "+
			"CTFS trace.  The argument is the `<program>.ct` the CodeTracer "+
			"backend-manager's `record-web` wrote for a browser WASM session; its "+
			"boundary log is stored inside it.  Pass the ORIGINAL, uninstrumented "+
			".wasm.")

	// Streaming boundary-log replay (WASM-Replay-Snapshots-And-Slices.md §2).
	// The recording is consumed as it arrives and re-executed in lockstep, so
	// snapshots and slices exist by the time the page stops rather than being
	// derived in a pass afterwards.
	var boundaryStreamPath string
	flags.StringVar(&boundaryStreamPath, "boundary-stream", "",
		"Consumes a boundary recording as it is still being produced, "+
			"re-executing in lockstep.  The only accepted value is `-`: the CTBL "+
			"boundary log is read from stdin, which is what `record-web "+
			"--snapshot-consumer` provides and where closing the pipe ends the "+
			"stream.  The stream carries its own metadata, so --boundary-log is not "+
			"given with it.")

	var boundaryManifestPath string
	flags.StringVar(&boundaryManifestPath, "boundary-manifest", "",
		"Path to the `ct-instrument` sidecar manifest for --boundary-log.  "+
			"Defaults to `<wasm>.manifest.json` when that exists.  The manifest's "+
			"boundary signatures are cross-checked against the module's own type "+
			"section; a disagreement is a hard error.")

	// Replay snapshots (WASM-Replay-Snapshots-And-Slices.md).  Deriving them
	// and seeking with them is the commercial half of the build split (§9);
	// the flags are declared in both variants so an open build can say so
	// rather than appear not to know the flag.  See snapshots_common.go.
	var snapshots snapshotOptions
	snapshots.register(flags)

	// Convention compliance follow-up — 2026-05-08 (Recorder-CLI-Conventions.md
	// §3 / §4 / §5):
	//
	// * `--out-dir` is the canonical output-directory flag.  When omitted, the
	//   recorder falls back to the `CODETRACER_WASM_RECORDER_OUT_DIR`
	//   environment variable so callers (CI runners, test harnesses, IDE
	//   extensions) can configure the output directory without rebuilding the
	//   command line.
	//
	// * The `--format` flag is intentionally absent.  Recorders are CTFS-only
	//   per §4; human-readable conversion is the job of `ct print` shipped
	//   with `codetracer-trace-format-nim`.  The wazero binary name is the
	//   one documented exception to §1's `codetracer-<lang>-recorder`
	//   pattern (this is a fork of Tetrate's wazero with tracing layered in,
	//   not a CodeTracer-named tool).  See AUDIT-CTFS-2026-05.md
	//   "Convention compliance follow-up — 2026-05-08".
	var outDir string
	flags.StringVar(&outDir, "out-dir", "",
		"Directory where to save the CTFS trace bundle.  Falls back to the "+
			"CODETRACER_WASM_RECORDER_OUT_DIR environment variable when this "+
			"flag is omitted.  Use 'ct print' from codetracer-trace-format-nim "+
			"to convert the bundle to a human-readable JSON for debugging or "+
			"golden-snapshot fixtures.")

	cacheDir := cacheDirFlag(flags)

	_ = flags.Parse(args)

	if help {
		printRunUsage(stdErr, flags)
		return 0
	}

	if flags.NArg() < 1 {
		fmt.Fprintln(stdErr, "missing path to wasm file")
		printRunUsage(stdErr, flags)
		return 1
	}

	if memProfile != "" {
		defer writeHeapProfile(stdErr, memProfile)
	}

	if cpuProfile != "" {
		stopCPUProfile := startCPUProfile(stdErr, cpuProfile)
		defer stopCPUProfile()
	}

	wasmPath := flags.Arg(0)
	wasmFile := path.Base(wasmPath)
	wasmArgs := flags.Args()[1:]
	if len(wasmArgs) > 1 {
		// Skip "--" if provided
		if wasmArgs[0] == "--" {
			wasmArgs = wasmArgs[1:]
		}
	}

	// Don't use map to preserve order
	var env []string
	if envInherit {
		envs = append(os.Environ(), envs...)
	}
	for _, e := range envs {
		fields := strings.SplitN(e, "=", 2)
		if len(fields) != 2 {
			fmt.Fprintf(stdErr, "invalid environment variable: %s\n", e)
			return 1
		}
		env = append(env, fields[0], fields[1])
	}

	rc, _, fsConfig := validateMounts(mounts, stdErr)
	if rc != 0 {
		return rc
	}

	wasm, err := os.ReadFile(wasmPath)
	if err != nil {
		fmt.Fprintf(stdErr, "error reading wasm binary: %v\n", err)
		return 1
	}

	wasmExe := filepath.Base(wasmPath)

	var rtc wazero.RuntimeConfig
	if useInterpreter {
		rtc = wazero.NewRuntimeConfigInterpreter()
	} else {
		rtc = wazero.NewRuntimeConfig()
	}

	ctx := maybeHostLogging(context.Background(), logging.LogScopes(hostlogging), stdErr)

	if rc, cache := maybeUseCacheDir(cacheDir, stdErr); rc != 0 {
		return rc
	} else if cache != nil {
		rtc = rtc.WithCompilationCache(cache)
	}

	if timeout > 0 {
		newCtx, cancel := context.WithTimeout(ctx, timeout)
		ctx = newCtx
		defer cancel()
		rtc = rtc.WithCloseOnContextDone(true)
	} else if timeout < 0 {
		fmt.Fprintf(stdErr, "timeout duration may not be negative, %v given\n", timeout)
		printRunUsage(stdErr, flags)
		return 1
	}

	if rc, sockCfg := validateListens(listens, stdErr); rc != 0 {
		return rc
	} else {
		ctx = sock.WithConfig(ctx, sockCfg)
	}

	rt := wazero.NewRuntimeWithConfig(ctx, rtc)
	defer rt.Close(ctx)

	// Because we are running a binary directly rather than embedding in an application,
	// we default to wiring up commonly used OS functionality.
	conf := wazero.NewModuleConfig().
		WithStdout(stdOut).
		WithStderr(stdErr).
		WithStdin(os.Stdin).
		WithRandSource(rand.Reader).
		WithFSConfig(fsConfig).
		WithSysNanosleep().
		WithSysNanotime().
		WithSysWalltime().
		WithArgs(append([]string{wasmExe}, wasmArgs...)...)
	for i := 0; i < len(env); i += 2 {
		conf = conf.WithEnv(env[i], env[i+1])
	}

	guest, err := rt.CompileModule(ctx, wasm)
	if err != nil {
		fmt.Fprintf(stdErr, "error compiling wasm binary: %v\n", err)
		return 1
	}

	// CTFS-only writer dispatch (Recorder-CLI-Conventions.md §4).  Every
	// run produces a single multi-stream `.ct` container via the cgo binding
	// in `tracewriter/ctfs_writer.go`, which calls into the C FFI exposed by
	// `codetracer-trace-format-nim`.  The legacy three-file JSON writer
	// (`trace.json` + `trace_metadata.json` + `trace_paths.json`) was
	// removed alongside the `tracewriter.GoWriter` deletion — see
	// AUDIT-CTFS-2026-05.md ("Convention compliance follow-up — 2026-05-08")
	// for the full record.
	//
	// `CODETRACER_WASM_RECORDER_DISABLED` short-circuits recording entirely
	// so the wazero process can be wrapped under recording-aware harnesses
	// (CI, IDE extensions) without rebuilding the command line.
	var recorder tracewriter.TraceRecorder
	disabled := os.Getenv("CODETRACER_WASM_RECORDER_DISABLED") != ""
	if outDir == "" {
		// Fall back to CODETRACER_WASM_RECORDER_OUT_DIR per
		// `Recorder-CLI-Conventions.md` §5.
		if envOutDir := os.Getenv("CODETRACER_WASM_RECORDER_OUT_DIR"); envOutDir != "" {
			outDir = envOutDir
		}
	}
	if outDir != "" && !disabled {
		recorder = tracewriter.NewCtfsTraceWriter()
	}

	// Boundary-log replay is a self-contained execution mode: it drives the
	// recorded exported calls itself rather than running `_start`, and
	// supplies every import from the recording rather than from WASI or a
	// live host.  It therefore short-circuits the WASI detection and the
	// ordinary instantiate-and-run path below.
	if boundaryLogPath != "" || boundaryStreamPath != "" {
		if stylusTracePath != "" {
			fmt.Fprintln(stdErr, "--boundary-log and --stylus are mutually exclusive: "+
				"each supplies the module's imports from a different recording")
			return 1
		}
		return doBoundaryLogReplay(ctx, boundaryReplayRequest{
			runtime:      rt,
			compiled:     guest,
			moduleConfig: conf,
			recorder:     recorder,
			outDir:       outDir,
			traceName:    wasmFile,
			wasmPath:     wasmPath,
			logPath:      boundaryLogPath,
			streamPath:   boundaryStreamPath,
			stdin:        os.Stdin,
			manifestPath: boundaryManifestPath,
			snapshots:    snapshots,
		}, stdOut, stdErr)
	}

	if snapshots.requested() {
		fmt.Fprintln(stdErr, "the snapshot flags apply to --boundary-log replay only: "+
			"snapshots are derived by re-executing a boundary recording, never captured "+
			"from a live run")
		return 1
	}

	var stylusState *stylus.StylusTrace
	if stylusTracePath != "" {
		stylusState, err = stylus.Instantiate(ctx, rt, stylusTracePath, recorder)
		if err != nil {
			fmt.Fprintf(stdErr, "error reading stylus trace: %v\n", err)
			return 1
		}
		conf = conf.WithStartFunctions()
	}

	// TODO: detect if the stylus functions are present and show error if there is no stylus trace file
	switch detectImports(guest.ImportedFunctions()) {
	case modeWasi:
		wasi_snapshot_preview1.MustInstantiate(ctx, rt)
	case modeWasiUnstable:
		// Instantiate the current WASI functions under the wasi_unstable
		// instead of wasi_snapshot_preview1.
		wasiBuilder := rt.NewHostModuleBuilder("wasi_unstable")
		wasi_snapshot_preview1.NewFunctionExporter().ExportFunctions(wasiBuilder)
		_, err = wasiBuilder.Instantiate(ctx)
	}

	var module api.Module
	if err == nil {
		module, err = rt.InstantiateModuleWithRecord(ctx, guest, conf, recorder)
	}

	if err != nil {
		// produceTrace MUST run on every termination path, not just
		// clean *sys.ExitError exits.  A Rust panic!() raises a wasm
		// `unreachable` trap which surfaces as a generic error here;
		// without writing the trace we silently lose every recorded
		// step/call/event up to the trap (the very debugging signal
		// the user opened the recorder for).  The interpreter has
		// already registered an EventKindError io_event capturing the
		// trap reason — we just have to flush the .ct bundle to disk.
		if exitErr, ok := err.(*sys.ExitError); ok {
			exitCode := exitErr.ExitCode()
			if exitCode == sys.ExitCodeDeadlineExceeded {
				fmt.Fprintf(stdErr, "error: %v (timeout %v)\n", exitErr, timeout)
			}
			if !produceTrace(outDir, wasmFile, recorder, stdErr) && exitCode == 0 {
				return 1
			}
			return int(exitCode)
		}
		fmt.Fprintf(stdErr, "error instantiating wasm binary: %v\n", err)
		produceTrace(outDir, wasmFile, recorder, stdErr)
		return 1
	}

	if stylusTracePath != "" {
		return finishStylusReplay(ctx, stylusState, module, outDir, wasmFile, recorder, stdErr)
	}
	// Without --stylus there is nothing left to call: instantiating the module
	// already ran _start.

	if !produceTrace(outDir, wasmFile, recorder, stdErr) {
		return 1
	}

	return 0
}

// Exit statuses of a Stylus replay (`run --stylus`), beyond 0 for a
// conforming replay. AGENTS.md, "Host-trace conformance", describes the
// verdict and these statuses.
const (
	// exitStylusNonconforming: the replay did not consume the recorded
	// host trace exactly — an unmatched call, unconsumed events, a trap, or
	// a return value that differs — or the run could not write its trace
	// or its verdict.
	exitStylusNonconforming = 1

	// exitStylusUnverified: the replay completed but compared no host call,
	// so nothing shows the replayed program is the recorded one. Distinct
	// from both success and divergence, so no caller can read it as either.
	exitStylusUnverified = 3
)

// finishStylusReplay drives the Stylus entrypoint against the recorded host
// trace, reaches the host-trace conformance verdict, and reports it on
// stderr, in the verdict sidecar and in the exit status.
//
// Every failure branch used to report to stderr and fall through to
// `return 0`, so a Stylus run that read no argument, trapped in the
// entrypoint, or returned a value the EVM trace disagrees with still looked
// successful to a CI job, a shell `&&`, or a wrapping tool. A diagnostic
// nobody's exit status can see is not a failure report. The trace is
// flushed on every path, so a partial recording is still there to debug.
func finishStylusReplay(ctx context.Context, stylusState *stylus.StylusTrace, module api.Module,
	outDir, wasmFile string, recorder tracewriter.TraceRecorder, stdErr logging.Writer,
) int {
	arg, err := stylusState.GetEntrypointArg()
	if err != nil {
		fmt.Fprintf(stdErr, "error reading stylus entrypoint argument: %v\n", err)
	}

	// A module with no `user_entrypoint` is not a Stylus contract's
	// module: most likely the crate's `export-abi` binary, built into
	// the same folder as its cdylib. `ExportedFunction` answers nil
	// for it, and calling that nil used to crash the process — a Go
	// nil dereference that the trace writer's signal handling turned
	// into "SIGSEGV: Illegal storage access" and exit 139.
	entrypoint := module.ExportedFunction("user_entrypoint")
	if entrypoint == nil {
		fmt.Fprintf(stdErr, "error: %s exports no user_entrypoint, so it is not a Stylus "+
			"contract's module (a crate's cdylib build exports it; its export-abi "+
			"binary does not)\n", wasmFile)
		stylusState.Fail("no call: the module exports no user_entrypoint",
			"the module is not a Stylus contract's module")
	} else if err == nil {
		res, callErr := entrypoint.Call(ctx, arg)
		if callErr != nil {
			fmt.Fprintf(stdErr, "error executing stylus entrypoint: %v\n", callErr)
			// A no-op when the trap was a host-call mismatch: that
			// failure was recorded first and is the cause.
			stylusState.Fail(fmt.Sprintf("a trap: %v", callErr), "the entrypoint trapped")
		}

		retval, err := stylusState.GetReturnedValue()
		if err != nil {
			fmt.Fprintf(stdErr, "error reading stylus user returned result: %v\n", err)
		}

		if len(res) != 1 || res[0] != retval {
			fmt.Fprintf(stdErr, "error mismatched return result in trace and execution\n")
			stylusState.FailReturnedValue(retval, res)
		}
	}

	report := stylusState.Finish()
	fmt.Fprintln(stdErr, report.Summary())
	if report.Failure != nil {
		fmt.Fprintf(stdErr, "error: %v\n", report.Failure)
	}

	traceWritten := produceTrace(outDir, wasmFile, recorder, stdErr)

	// The verdict sits beside the `.ct` whenever the run writes one, so the
	// pipeline that publishes the trace reads the verdict from the same
	// directory, and fills the trace's validation status from it.
	verdictWritten := true
	if outDir != "" && recorder != nil {
		if err := report.WriteSidecar(outDir); err != nil {
			fmt.Fprintf(stdErr, "error writing stylus host-trace conformance verdict: %v\n", err)
			verdictWritten = false
		}
	}

	switch {
	case report.Verdict == stylus.VerdictNonconforming:
		return exitStylusNonconforming
	case !traceWritten || !verdictWritten:
		return exitStylusNonconforming
	case report.Verdict == stylus.VerdictUnverified:
		return exitStylusUnverified
	}
	return 0
}

// produceTrace writes the recorded trace to outDir, when recording was
// requested, and reports whether the run's recording obligation was met.
// A run asked to record whose trace could not be written has failed: the
// caller must turn a false result into a non-zero exit status, because a
// failure visible only on stderr is invisible to every wrapping tool.
func produceTrace(outDir string, fileName string, recorder tracewriter.TraceRecorder, stdErr io.Writer) bool {
	if outDir == "" || recorder == nil {
		return true
	}
	workDir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(stdErr, "error creating trace: resolving the working directory: %v\n", err)
		return false
	}
	if err := recorder.ProduceTrace(outDir, fileName, workDir); err != nil {
		fmt.Fprintf(stdErr, "error creating trace: %v\n", err)
		return false
	}
	return true
}

func validateMounts(mounts sliceFlag, stdErr logging.Writer) (rc int, rootPath string, config wazero.FSConfig) {
	config = wazero.NewFSConfig()
	for _, mount := range mounts {
		if len(mount) == 0 {
			fmt.Fprintln(stdErr, "invalid mount: empty string")
			return 1, rootPath, config
		}

		readOnly := false
		if trimmed := strings.TrimSuffix(mount, ":ro"); trimmed != mount {
			mount = trimmed
			readOnly = true
		}

		// TODO: Support wasm paths with colon in them.
		var dir, guestPath string
		if clnIdx := strings.LastIndexByte(mount, ':'); clnIdx != -1 {
			dir, guestPath = mount[:clnIdx], mount[clnIdx+1:]
		} else {
			dir = mount
			guestPath = dir
		}

		// Eagerly validate the mounts as we know they should be on the host.
		if abs, err := filepath.Abs(dir); err != nil {
			fmt.Fprintf(stdErr, "invalid mount: path %q invalid: %v\n", dir, err)
			return 1, rootPath, config
		} else {
			dir = abs
		}

		if stat, err := os.Stat(dir); err != nil {
			fmt.Fprintf(stdErr, "invalid mount: path %q error: %v\n", dir, err)
			return 1, rootPath, config
		} else if !stat.IsDir() {
			fmt.Fprintf(stdErr, "invalid mount: path %q is not a directory\n", dir)
		}

		root := sysfs.DirFS(dir)
		if readOnly {
			root = &sysfs.ReadFS{FS: root}
		}

		config = config.(sysfs.FSConfig).WithSysFSMount(root, guestPath)

		if internalsys.StripPrefixesAndTrailingSlash(guestPath) == "" {
			rootPath = dir
		}
	}
	return 0, rootPath, config
}

// validateListens returns a non-nil net.Config, if there were any listen flags.
func validateListens(listens sliceFlag, stdErr logging.Writer) (rc int, config sock.Config) {
	for _, listen := range listens {
		idx := strings.LastIndexByte(listen, ':')
		if idx < 0 {
			fmt.Fprintln(stdErr, "invalid listen")
			return rc, config
		}
		port, err := strconv.Atoi(listen[idx+1:])
		if err != nil {
			fmt.Fprintln(stdErr, "invalid listen port:", err)
			return rc, config
		}
		if config == nil {
			config = sock.NewConfig()
		}
		config = config.WithTCPListener(listen[:idx], port)
	}
	return
}

const (
	modeDefault importMode = iota
	modeWasi
	modeWasiUnstable
)

type importMode uint

func detectImports(imports []api.FunctionDefinition) importMode {
	for _, f := range imports {
		moduleName, _, _ := f.Import()
		switch moduleName {
		case wasi_snapshot_preview1.ModuleName:
			return modeWasi
		case "wasi_unstable":
			return modeWasiUnstable
		}
	}
	return modeDefault
}

func maybeHostLogging(ctx context.Context, scopes logging.LogScopes, stdErr logging.Writer) context.Context {
	if scopes != 0 {
		return experimental.WithFunctionListenerFactory(ctx, logging.NewHostLoggingListenerFactory(stdErr, scopes))
	}
	return ctx
}

func cacheDirFlag(flags *flag.FlagSet) *string {
	return flags.String("cachedir", "", "Writeable directory for native code compiled from wasm. "+
		"Contents are re-used for the same version of wazero.")
}

func maybeUseCacheDir(cacheDir *string, stdErr io.Writer) (int, wazero.CompilationCache) {
	if dir := *cacheDir; dir != "" {
		if cache, err := wazero.NewCompilationCacheWithDir(dir); err != nil {
			fmt.Fprintf(stdErr, "invalid cachedir: %v\n", err)
			return 1, cache
		} else {
			return 0, cache
		}
	}
	return 0, nil
}

func printUsage(stdErr io.Writer) {
	fmt.Fprintln(stdErr, "wazero CLI")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Usage:\n  wazero <command>")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Commands:")
	fmt.Fprintln(stdErr, "  compile\tPre-compiles a WebAssembly binary")
	fmt.Fprintln(stdErr, "  run\t\tRuns a WebAssembly binary")
	fmt.Fprintln(stdErr, "  version\tDisplays the version of wazero CLI")
	fmt.Fprintln(stdErr)
	// Recorder-CLI-Conventions.md §1 / §4 / §5: the wazero binary is the
	// documented exception to the `codetracer-<lang>-recorder` naming pattern
	// (this is a fork of Tetrate's wazero with tracing layered in, not a
	// CodeTracer-named tool).  The trace bundle is always CTFS; convert it
	// with `ct print` from codetracer-trace-format-nim for human-readable
	// output.
	fmt.Fprintln(stdErr, "Recording:")
	fmt.Fprintln(stdErr, "  Pass `--out-dir <path>` to `wazero run` to produce a CTFS trace bundle.")
	fmt.Fprintln(stdErr, "  The CODETRACER_WASM_RECORDER_OUT_DIR environment variable provides a")
	fmt.Fprintln(stdErr, "  fallback when --out-dir is omitted; CODETRACER_WASM_RECORDER_DISABLED=1")
	fmt.Fprintln(stdErr, "  skips recording entirely.  Use `ct print` from codetracer-trace-format-nim")
	fmt.Fprintln(stdErr, "  to convert the bundle to a human-readable JSON.  The `wazero` binary name")
	fmt.Fprintln(stdErr, "  is the one documented exception to the codetracer-<lang>-recorder pattern.")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "  Pass `--boundary-log <program>.ct` to materialise a trace from a browser")
	fmt.Fprintln(stdErr, "  WASM boundary recording by re-executing the ORIGINAL, uninstrumented")
	fmt.Fprintln(stdErr, "  module against it (WASM-Instrumentation-Layer.md §6), or")
	fmt.Fprintln(stdErr, "  `--boundary-stream -` to replay one from stdin while it is being recorded.")
	fmt.Fprintln(stdErr)
	if snapshotsAvailable {
		fmt.Fprintln(stdErr, "  This build derives replay snapshots (--snapshots) and can materialise a")
		fmt.Fprintln(stdErr, "  sub-range of a recording without re-executing everything before it")
		fmt.Fprintln(stdErr, "  (--seek-from / --seek-to, WASM-Replay-Snapshots-And-Slices.md).")
	} else {
		fmt.Fprintln(stdErr, "  This build replays and materialises every recording completely and")
		fmt.Fprintln(stdErr, "  correctly, including one whose `.ct` already carries snapshot namespaces,")
		fmt.Fprintln(stdErr, "  which it reads and ignores.  It does not derive snapshots or seek with")
		fmt.Fprintln(stdErr, "  them, so reaching a point in the middle costs a linear replay.")
	}
}

func printCompileUsage(stdErr io.Writer, flags *flag.FlagSet) {
	fmt.Fprintln(stdErr, "wazero CLI")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Usage:\n  wazero compile <options> <path to wasm file>")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Options:")
	flags.PrintDefaults()
}

func printRunUsage(stdErr io.Writer, flags *flag.FlagSet) {
	fmt.Fprintln(stdErr, "wazero CLI")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Usage:\n  wazero run <options> <path to wasm file> [--] <wasm args>")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Options:")
	flags.PrintDefaults()
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Environment:")
	fmt.Fprintln(stdErr, "  CODETRACER_WASM_RECORDER_OUT_DIR  Fallback for --out-dir.")
	fmt.Fprintln(stdErr, "  CODETRACER_WASM_RECORDER_DISABLED When set, runs the target without recording.")
	fmt.Fprintln(stdErr)
	fmt.Fprintln(stdErr, "Output format:")
	fmt.Fprintln(stdErr, "  The recorder always writes a CTFS trace bundle (`Recorder-CLI-Conventions.md`")
	fmt.Fprintln(stdErr, "  §4).  Pipe the bundle through `ct print` from codetracer-trace-format-nim for")
	fmt.Fprintln(stdErr, "  human-readable JSON output.")
}

func startCPUProfile(stdErr io.Writer, path string) (stopCPUProfile func()) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintf(stdErr, "error creating cpu profile output: %v\n", err)
		return func() {}
	}

	if err := pprof.StartCPUProfile(f); err != nil {
		f.Close()
		fmt.Fprintf(stdErr, "error starting cpu profile: %v\n", err)
		return func() {}
	}

	return func() {
		defer f.Close()
		pprof.StopCPUProfile()
	}
}

func writeHeapProfile(stdErr io.Writer, path string) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintf(stdErr, "error creating memory profile output: %v\n", err)
		return
	}
	defer f.Close()
	runtime.GC()
	if err := pprof.WriteHeapProfile(f); err != nil {
		fmt.Fprintf(stdErr, "error writing memory profile: %v\n", err)
	}
}

type sliceFlag []string

func (f *sliceFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *sliceFlag) Set(s string) error {
	*f = append(*f, s)
	return nil
}

type logScopesFlag logging.LogScopes

func (f *logScopesFlag) String() string {
	return logging.LogScopes(*f).String()
}

func (f *logScopesFlag) Set(input string) error {
	for _, s := range strings.Split(input, ",") {
		switch s {
		case "":
			continue
		case "all":
			*f |= logScopesFlag(logging.LogScopeAll)
		case "clock":
			*f |= logScopesFlag(logging.LogScopeClock)
		case "filesystem":
			*f |= logScopesFlag(logging.LogScopeFilesystem)
		case "memory":
			*f |= logScopesFlag(logging.LogScopeMemory)
		case "proc":
			*f |= logScopesFlag(logging.LogScopeProc)
		case "poll":
			*f |= logScopesFlag(logging.LogScopePoll)
		case "random":
			*f |= logScopesFlag(logging.LogScopeRandom)
		case "sock":
			*f |= logScopesFlag(logging.LogScopeSock)
		default:
			return errors.New("not a log scope")
		}
	}
	return nil
}
