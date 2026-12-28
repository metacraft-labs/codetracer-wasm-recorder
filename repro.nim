## Reprobuild dev env + build recipe for codetracer-wasm-recorder.
##
## codetracer-wasm-recorder is a Go module (a fork of
## ``github.com/tetratelabs/wazero``) that ships the ``wazero`` CLI with
## CodeTracer execution tracing. ``repro build`` and ``repro test`` do the
## same work as ``just build`` and ``just test`` (Repo-Requirements
## "``just`` <-> ``repro`` Equivalence"): the same ``wazero`` binary, and the
## same tests, run the same way. The recipe expresses that work natively,
## through typed tool edges: it does not delegate to ``just`` or ``make``, to
## a recursive ``repro``, or to a ``sh -c`` wrapper, because a wrapped
## command is opaque to the engine, which then cannot see what it reads,
## cannot cache or invalidate it, and cannot tell which tools ran.
##
## **Inventory, one-for-one with the Justfile.**
##
##   * ``default`` -- ``just build``: ``go build -o wazero ./cmd/wazero`` in
##     the dev shell, where ``scripts/detect-trace-format.sh`` turns cgo on
##     and points it at the trace-writer library. So the binary links the
##     CTFS writer (``tracewriter/ctfs_writer.go``, ``//go:build cgo``) and
##     records; the ``!cgo`` stub only refuses to. Here that is two edges:
##     the writer library and the cgo ``go build``.
##   * ``test`` -- ``just test`` = ``make test`` followed by
##     ``just test-detect-trace-format``. ``make test`` is three ``go test``
##     runs, one per Go module:
##
##       - ``go test -timeout 300s ./...`` at the root (cgo on, as above);
##       - ``go test -timeout 300s ./...`` in ``internal/version/testdata``
##         (cgo on in the dev shell; off here, see that edge);
##       - ``CGO_ENABLED=0 WASM_BINARY_PATH=testdata/test.wasm go test ./...``
##         in ``internal/integration_test/fuzz/wazerolib``;
##
##     and ``test-detect-trace-format`` is ``bash
##     tests/detect-trace-format-test.sh``. Each is an edge below (the
##     fuzz-library one reads a module cache a ``go mod download`` edge
##     fills; see that edge), and each ``go test`` runs under the test
##     census (below). The
##     root run also needs three things the dev shell or CI provides
##     beforehand, and each is an edge here too: the trace-writer library
##     cgo links, the ``ct-print`` the recorder tests decode traces with
##     (``../codetracer-trace-format-nim/ct-print``, ``ctPrintPath`` in
##     ``cmd/wazero/wazero_test.go``; without it those tests skip), and the
##     wasm fixtures compiled from Rust.
##
## **The wasm fixtures.** ``cmd/wazero`` compiles its wasm fixtures from
## committed Rust sources during the test run, with the ``rustc`` on
## ``PATH`` (``recorder_golden_fixtures_test.go``,
## ``rust_fixture_test.go``), and stamps each build with the compiler
## identity, the flags and the source bytes; a run whose stamp matches
## reuses the build. Two tests own that construction and assert it is
## complete: ``TestRecorderGoldenFixturesBuild`` and
## ``TestRustFixtureBuilds``. The fixture edge runs exactly those two, in
## the root module's own ``go test``, and declares the files they produce;
## codetracer-wasm-instrumenter runs the same selector to obtain the same
## fixtures. The root edge then runs every other test of ``./...``
## (``-skip`` with the same selector), after the fixture edge and reading
## its outputs, so each test of ``make test``'s root run is run exactly once
## across the two edges. The builder, its stamp check and its atomic
## temporary outputs are unchanged: the root edge finds a matching stamp
## because both edges run the same SDK ``rustc``. The engine empties the
## two fixture directories before the fixture edge runs
## (``removeBeforeRun``), so the declared fixture files it then finds were
## built by that run: fixtures an earlier ``just test`` left behind cannot
## satisfy the edge, and a stamp left behind cannot make a builder skip its
## build. A missing or renamed builder test therefore fails the edge twice
## over: its fixtures are absent, and its census (below) names the test that
## did not run.
##
## **The test census.** ``go test`` exits 0 when nothing was tested: a
## module whose test files are gone reports "[no test files]", and a binary
## whose tests were all renamed or deselected prints "no tests to run". An
## edge that ran ``go test`` directly would pass on exactly the change it
## exists to catch. So each ``go test`` edge runs ``go test -json`` under
## ``internal/testing/gotestcensus``, built by its own cgo-less edge, which
## reads the event stream, prints it as ``-v`` output, and fails the edge
## unless the run shows what the edge states: the exact set of top-level
## tests for the fixture, version and fuzz-library edges, each passing;
## for the root edge, at least one passing test and no package whose test
## binary ran without running a test, except the two benchmark-only
## packages it names. The census writes a result file only when every check
## holds, and that file is a required output of the edge, removed before
## each run. The tests that run, and how, are the ones ``make test`` runs;
## the census only adds the check.
##
## **Go edges.** Every ``go`` edge runs the SDK's ``go`` with:
##
##   * cgo on (except the fuzz-library edge, which ``make test`` runs with
##     ``CGO_ENABLED=0``, and the version-module edge, whose test links no
##     cgo package), ``CC`` the SDK's C compiler wrapper,
##     ``CGO_CFLAGS`` naming the writer's public header directory and
##     ``CGO_LDFLAGS`` its library directory plus an rpath to it, so the
##     test binaries find the shared library at run time;
##   * an edge-owned Go state (build cache, ``GOPATH``, module cache,
##     ``TMPDIR``) that the engine empties before every run, no user
##     ``go env`` file, ``GOTOOLCHAIN=local`` and ``GOPROXY=off``: the
##     modules vendor or replace every dependency, so nothing is
##     downloaded;
##   * ``-count=1`` and ``-json``. Neither changes which tests run:
##     ``-count=1`` keeps Go from replaying a cached result, and ``-json``
##     feeds the test census, which prints the stream as ``-v`` would, so
##     the edge's log names every test and its outcome and a run can be
##     checked against ``just test`` test by test.
##
## **Relinking.** Go's build cache keys a cgo link on its flags, not on the
## bytes of the libraries they name, so a rebuilt writer library in an
## unchanged directory would be served from a cached link (the dev shell's
## detect script works around this with a content-named ``-L`` directory).
## Here the writer library is a declared input of every cgo edge, so its
## bytes are part of the action-cache key and a changed library reruns the
## edge, and the Go build cache is edge-owned scratch that the engine
## empties before every run, so a run that happens relinks from nothing.
##
## **The writer and ct-print.** Both are the owning producer's typed
## edges, ``build_writer_artifacts.buildSharedLib`` and ``buildCtPrint``
## from ``codetracer-trace-format-nim``, constructed once here. They compile
## with the same SDK C compiler wrapper the Go edges link with
## (``compilerSdkRefs``), so everything links one zstd, and they read the Nim
## packages the writer requires (``stew``, ``results``) from the pinned
## sibling checkouts ``../nim-stew`` and ``../nim-results``
## (``nimDependencyDirs``); with those given the compile also passes
## ``--noNimblePath``, so it reads nothing from the host's ``~/.nimble``.
## ``repro.lock`` pins both siblings and the trace-format-nim revision,
## because the ``pinned:`` block of the package names them.
##
## **The compiler SDK.** ``test_sdk_tools.nim``: Go 1.24, fenix stable
## ``rustc`` with the ``wasm32-wasip1`` standard library, and the native C
## compiler wrapper carrying the pinned zstd, all from this repository's
## committed ``flake.lock`` -- the toolchain ``shell.nix`` provides -- and
## provisioned as declared packages rather than taken from whatever the
## host's ``PATH`` holds.
##
## **Platforms.** Linux and macOS run the whole inventory. On Windows the
## cgo edges cannot run yet: the SDK above has no Windows realization (no
## Nix), and reprobuild has no supported provisioning for a Windows Go/cgo
## toolchain (Go, a MinGW gcc for cgo, a MinGW-linkable zstd, and the writer
## built as a library that linker can consume). Each cgo edge is therefore
## an edge on Windows that fails with a message naming exactly that, rather
## than a guessed toolchain, a dropped edge or the cgo-less stub build. The
## cgo-less edges (the census build, the version-module and fuzz-library
## tests) and the detect-script test keep their real edges there, with
## ``go`` and ``bash`` from the runner's ``PATH``.
##
## **Tool provisioning.** ``defaultToolProvisioning "path"``: ``git``,
## ``bash``, ``sh`` and the coreutils the detect-script test links come from
## ``PATH`` (the dev shell on Linux/macOS, the runner on Windows). Path
## mode takes a tool from ``PATH`` only, and the SDK and ``nim`` are not on
## the dev shell's ``PATH``, so the committed ``repro-tool-provisioning.toml``
## overrides them to ``nix`` on Linux and macOS: they are realized from their
## Nix expressions there, by every checkout and in CI alike.

import std/os
import repro_project_dsl
import repro_dsl_stdlib/foreign_env
import repro_dsl_stdlib/packages/sh
when not defined(windows):
  import test_sdk_tools
  import "../codetracer-trace-format-nim/build_writer_artifacts"

const
  nimRoot = "../codetracer-trace-format-nim"
    ## The trace-format-nim checkout that owns the writer library and
    ## ``ct-print``.
  writerNimDependencyRoots = ["../nim-stew", "../nim-results"]
    ## Sibling checkouts of the Nim packages ``codetracer_trace_format.nimble``
    ## requires (``stew``, ``results``), handed to the trace-format-nim
    ## constructors.
  goScratchRoot = ".repro/build/go"
    ## Parent of every Go edge's scratch tree.
  fixtureTestSelector =
    "^(TestRecorderGoldenFixturesBuild|TestRustFixtureBuilds)$"
    ## The ``cmd/wazero`` tests that construct the wasm fixtures. The
    ## fixture edge runs them (``-run``) and the root edge runs everything
    ## else (``-skip``).
  goldenFixtureDir = "cmd/wazero/testdata/recorder-golden/build"
    ## ``goldenFixtureOutDir`` in ``cmd/wazero/recorder_golden_fixtures_test.go``.
  goldenFixtureNames = ["aggregates", "collections", "column_aware", "control_flow",
                        "nested_calls", "odd_values", "panic_path", "wide_integers"]
    ## ``goldenFixtureNames`` in the same file. The builder itself fails if
    ## this list and the ``.rs`` sources disagree; the copy here only names
    ## the declared outputs.
  rustFixtureDir = "cmd/wazero/testdata/build"
    ## ``rustFixtureOutDir`` in ``cmd/wazero/rust_fixture_test.go``.
  goModuleInputs = ["go.mod", "go.sum", "vendor", "*.go", "testdata",
                    "test_code", "api", "cmd", "examples", "experimental",
                    "imports", "internal", "sys", "tracewriter"]
    ## The root Go module: its manifests, vendored dependencies, every
    ## package directory ``./...`` reaches, and the test data its tests
    ## read (``test_code/rust_test.rs`` is the source of the ``rust_test``
    ## fixture). The two nested modules sit under ``internal``.
  fixtureCensus = ["-expect", "TestRecorderGoldenFixturesBuild",
                   "-expect", "TestRustFixtureBuilds"]
    ## The fixture edge's census: exactly the two tests
    ## ``fixtureTestSelector`` names, each passing.
  rootCensus = [
    "-allow-no-tests",
    "github.com/tetratelabs/wazero/internal/integration_test/libsodium",
    "-allow-no-tests",
    "github.com/tetratelabs/wazero/internal/integration_test/stdlibs"]
    ## The root edge's census: at least one test passes, and every package
    ## whose test binary runs runs a test, except these two, which hold
    ## benchmarks only (``make test`` runs them as "no tests to run";
    ## their benchmarks run in the integration workflow).
  versionCensus = ["-expect", "TestGetWazeroVersion"]
    ## ``internal/version/testdata/main_test.go``'s one test.
  fuzzCensus = ["-expect", "TestReRunFailedRequireNoDiffCase",
                "-expect", "TestReRunFailedValidateCase"]
    ## ``internal/integration_test/fuzz/wazerolib``'s two tests. Each skips
    ## when it cannot read ``WASM_BINARY_PATH``; the census requires both to
    ## pass, so a missing ``testdata/test.wasm`` fails the edge too.
  windowsCgoCapabilityUnavailable =
    "codetracer-wasm-recorder: this edge builds or tests the recorder with " &
    "cgo (CGO_ENABLED=1), linking the codetracer-trace-format-nim CTFS " &
    "writer, and cannot run on Windows: capability unavailable. It needs, " &
    "provisioned and cached by reprobuild rather than taken from the " &
    "runner's PATH: (1) Go 1.24 (this repository's flake pins go_1_24); " &
    "(2) a MinGW-w64 gcc for cgo; (3) zstd headers and a MinGW-linkable " &
    "libzstd; (4) the codetracer-trace-format-nim C ABI writer built as a " &
    "library the MinGW linker can link (its Windows buildSharedLib edge " &
    "builds an MSVC DLL); (5) for the tests, fenix stable rustc with the " &
    "wasm32-wasip1 standard library. Reprobuild has no supported per-tool " &
    "provisioning for this toolchain on Windows yet, so this edge fails " &
    "instead of guessing one or building the cgo-less stub."
    ## Printed by each Windows stand-in for a cgo edge.

package codetracer_wasm_recorder:
  defaultToolProvisioning "path"

  uses:
    # Git -- `go build` stamps the module's VCS revision into the binary
    # (`-buildvcs=auto`) by running `git`, and `wazero version` reports that
    # revision. Without `git` the stamp is silently omitted and the binary
    # reports `dev`, so the `repro build` artefact would differ from the one
    # `just build` produces.
    "git"
    # The detect-script test (`tests/detect-trace-format-test.sh`): `bash`
    # runs it, and it links these tools into the scratch PATH it hands the
    # script under test. `cksum` and `env` have no reprobuild package and
    # come from the same PATH as the rest under path provisioning.
    "bash"
    "find"
    "head"
    "cut"
    "mkdir"
    "ln"
    "basename"
    "uname"
    "cat"
    "dirname"
    "mktemp"
    "rm"
    "chmod"
    "touch"
    "grep"
    "cmp"
    when defined(windows):
      # Go for the cgo-less edges (the test census, the version-module and
      # fuzz-library tests), from the runner's PATH (the SDK below has no
      # Windows realization), and the POSIX shell that prints each
      # capability-unavailable message.
      "go >=1.22"
      "sh"
    else:
      # The compiler SDK (``test_sdk_tools.nim``) and the Nim compiler the
      # trace-format-nim constructors drive.
      "recorder-go-sdk"
      "recorder-rustc-sdk"
      "recorder-cc-sdk"
      "nim >=2.2 <3.0"
      # The C backend name the trace-format-nim constructors put on their
      # edges (``SharedLibToolSelectors`` / ``CtPrintToolSelectors``); the
      # SDK wrapper precedes it on those edges' PATH and supplies zstd.
      when defined(linux):
        "gcc"
      elif defined(macosx):
        "clang"

    # Chocolatey — `choco pack` / `choco push` in this repo's
    # .github/workflows/publish-chocolatey.yml. Declared here rather than
    # installed on the runner: a tool this repo needs is this repo's
    # dependency, and leaving it to the machine means a developer and CI each
    # get whatever their box happens to carry.
    #
    # BOTH halves below are load-bearing and they answer different questions.
    # `platforms: [windows]` on the package (reprobuild's catalog) says where
    # chocolatey CAN exist; this guard says whether THIS recipe needs it here.
    # No package-side declaration can answer the second — which is why Nix
    # keeps meta.platforms beside lib.optionals, and Spack requires() beside
    # depends_on(when=). Do not delete the guard on the grounds that the
    # package now declares its platform.
    when defined(windows):
      "chocolatey"

  # The siblings CI clones next to the checkout, at the revision repro.lock
  # pins for each (setup-dev-env and clone-siblings refuse a sibling the
  # lock does not pin). None is named in `uses:`, because none is a tool the
  # build provisions, so `pinned:` records each one in the lock at a fixed
  # revision instead. A sibling left out here is dropped from the lock by
  # the next refresh, and CI then has no revision to clone it at. The names
  # are the bare repository names the lock's `deps` use.
  pinned:
    # Cloned through `.github/sibling-repos`, which every workflow that runs
    # setup-dev-env without its own `siblings:` list reads. This recipe imports
    # `../codetracer-trace-format-nim/build_writer_artifacts` and builds the
    # writer and ct-print from that checkout, against `../nim-stew` and
    # `../nim-results` (`writerNimDependencyRoots`); the dev shell's
    # scripts/detect-trace-format.sh builds the writer from the same
    # checkout. codetracer-trace-format is the cross-repo tests' pin too.
    "codetracer-trace-format"
    "codetracer-trace-format-nim"
    "nim-stew"
    "nim-results"
    # Cloned by cross-repo-tests.yml, which builds codetracer's db-backend
    # and runs its WASM flow tests against this repository's wazero.
    # codetracer is cloned at the lock's revision unless the run names an
    # explicit `codetracer_ref`; db-backend's build compiles the MCR
    # emulator from codetracer-native-recorder.
    "codetracer"
    "codetracer-native-recorder"

  # The primary shipping artefact. The on-disk binary is ``wazero`` (the
  # one documented exception to the ``codetracer-<lang>-recorder`` naming
  # pattern); a Nim identifier must be a valid ident so it is declared
  # ``wazero`` directly. The actual compile is the explicit ``build:``
  # edge below.
  executable wazero:
    name: "wazero"

  devEnv:
    when not defined(windows):
      useFlakeDevShell()

    activity "default"

  build:
    let root = activeProviderProjectRoot()
    const binSuffix = (when defined(windows): ".exe" else: "")
    const wazeroBinary = "wazero" & binSuffix

    proc rooted(paths: openArray[string]): seq[string] =
      ## The engine resolves an action's relative input, output and scratch
      ## paths against the action's working directory. Two edges below run
      ## in a nested module's directory, so every edge's paths are anchored
      ## to this repository's root explicitly.
      for path in paths:
        result.add(normalizedPath(root / path))

    proc goScratch(edge: string): tuple[dirs: seq[string];
                                        env: seq[(string, string)]] =
      ## The Go state one edge owns: a build cache, ``GOPATH``, module cache
      ## and ``TMPDIR`` under ``.repro/build/go/<edge>``, which the engine
      ## empties before every run (module doc, "Relinking"). No user-level
      ## ``go env`` file, no toolchain switch, no module download.
      let base = root / goScratchRoot / edge
      result.dirs = @[base / "go-build-cache", base / "gopath",
                      base / "tmp"]
      result.env = @[
        ("GOCACHE", base / "go-build-cache"),
        ("GOPATH", base / "gopath"),
        ("GOMODCACHE", base / "gopath/pkg/mod"),
        ("GOENV", "off"),
        ("GOTOOLCHAIN", "local"),
        ("GOPROXY", "off"),
        ("TMPDIR", base / "tmp")]

    # The Go that the cgo-less edges run: the SDK's off Windows, the runner's
    # ``PATH`` Go on Windows (module doc, "Platforms"). Cgo is off on those
    # edges, so they need no C compiler.
    let goSelector = (when defined(windows): "go" else: "recorder-go-sdk")
    let plainGoTools = @[goSelector]

    # ---- The test census ------------------------------------------------
    #
    # Module doc, "The test census". One cgo-less ``go build`` of
    # ``internal/testing/gotestcensus``, which every ``go test`` edge runs
    # its ``go test -json`` under.
    let censusBinary = root / ".repro/build/bin" / ("gotestcensus" & binSuffix)
    let censusScratch = goScratch("test-census-build")
    let censusBuildCall = publicCliCall(goSelector, goSelector, "",
      "codetracer-wasm-recorder.go-build-test-census", @[
        cliArgSeq("args", @["build", "-buildvcs=false", "-o", censusBinary,
          "./internal/testing/gotestcensus"], kind = cpkPositional)])
    let censusBuild = buildAction(
      "codetracer-wasm-recorder.go-build-test-census", censusBuildCall,
      inputs = rooted(@["go.mod", "go.sum", "vendor/modules.txt",
        "internal/testing/gotestcensus"]),
      outputs = @[censusBinary],
      scratchDirs = censusScratch.dirs,
      env = @[("CGO_ENABLED", "0")] & censusScratch.env,
      toolIdentityRefs = plainGoTools,
      dependencyPolicy = automaticMonitorPolicy())

    proc censusResult(edge: string): string =
      ## The census file the edge ``codetracer-wasm-recorder.<edge>`` must
      ## produce: written by ``gotestcensus`` only when the expected tests
      ## ran and passed.
      root / ".repro/build/test-census" / (edge & ".json")

    proc goTestUnderCensus(edge: string; expectations: openArray[string];
                           goTestArgs: openArray[string]): PublicCliCall =
      ## ``gotestcensus <expectations> -- go test -json <goTestArgs>``.
      ## ``-json`` takes the place of ``-v``: the census prints the stream
      ## as ``-v`` output, so the edge's log still names every test and its
      ## outcome. ``go`` is the one the edge's tool refs put on ``PATH``.
      var argv = @[censusBinary, "-result", censusResult(edge)]
      argv.add(expectations)
      argv.add(@["--", "go", "test", "-json"])
      argv.add(goTestArgs)
      inlineExecCall(argv)

    var cgoEdges: seq[BuildActionDef]

    when defined(windows):
      # No supported Windows provisioning exists for the cgo toolchain
      # (module doc, "Platforms"). Each stand-in keeps its edge in the
      # Windows graph and fails with the capability that is missing; it
      # builds and tests nothing.
      proc capabilityUnavailable(edge: string): BuildActionDef =
        let call = publicCliCall("sh", "sh", "",
          "codetracer-wasm-recorder." & edge & ".windows-unavailable", @[
            cliArgSeq("args", @["-c",
              "printf '%s\\n' \"$1\" >&2; exit 1", "sh",
              windowsCgoCapabilityUnavailable], kind = cpkPositional)])
        buildAction("codetracer-wasm-recorder." & edge, call,
          toolIdentityRefs = @["sh"], cacheable = false)

      let wazeroBuild = capabilityUnavailable("go-build")
      cgoEdges = @[capabilityUnavailable("go-test-fixtures"),
                   capabilityUnavailable("go-test-root")]
    else:
      const goTools = @["recorder-go-sdk", "recorder-cc-sdk"]
      const goTestTools = goTools & @["recorder-rustc-sdk"]

      # ---- The trace-writer library and ct-print -----------------------
      #
      # The owning producer's edges (module doc, "The writer and
      # ct-print"). ``buildSharedLib`` / ``buildCtPrint`` require the Nim
      # dependency directories absolute and existing, and declare them as
      # inputs of their edges.
      # The provider also runs this body once while it starts up, with no
      # project root to resolve them against; nothing that pass registers
      # is kept, so it gets no directories instead of relative ones the
      # constructors would refuse.
      var writerNimDependencyDirs: seq[string] = @[]
      if not providerStartupBodyActive():
        for dependencyRoot in writerNimDependencyRoots:
          writerNimDependencyDirs.add(normalizedPath(root / dependencyRoot))
      let writerLibrary = buildSharedLib(nimRoot,
        compilerSdkRefs = @["recorder-cc-sdk"],
        nimDependencyDirs = writerNimDependencyDirs)
      let ctPrint = buildCtPrint(nimRoot,
        compilerSdkRefs = @["recorder-cc-sdk"],
        nimDependencyDirs = writerNimDependencyDirs)
      for action in [writerLibrary, ctPrint]:
        appendRegisteredActionToolIdentityRefs(action.id, ["nim"])

      let writerDir = normalizedPath(root / nimRoot)
      let writerInputs = rooted(@[sharedLibraryPath(nimRoot),
        nimRoot / "include", "tracewriter/codetracer_trace_writer.h",
        "tracewriter/codetracer_trace_writer_columns.h"])
      let cgoEnv = @[
        # The cgo package variant the dev shell builds, tests and ships.
        ("CGO_ENABLED", "1"),
        # The SDK's C compiler wrapper, by the name it carries in the SDK.
        ("CC", "cc"),
        ("CGO_CFLAGS", "-I" & writerDir / "include"),
        ("CGO_LDFLAGS", "-L" & writerDir & " -Wl,-rpath," & writerDir)]

      # ---- Primary build edge (the `default` collection) ---------------
      #
      # ``just build``: ``go build -o wazero ./cmd/wazero`` with cgo on and
      # the writer linked (module doc, "Inventory"). ``git`` stamps the
      # VCS revision.
      let buildScratch = goScratch("build")
      let buildCall = publicCliCall("recorder-go-sdk", "recorder-go-sdk", "",
        "codetracer-wasm-recorder.go-build", @[
          cliArgSeq("args", @["build", "-o", wazeroBinary, "./cmd/wazero"],
            kind = cpkPositional)])
      let wazeroBuild = buildAction("codetracer-wasm-recorder.go-build",
        buildCall,
        deps = @[writerLibrary.id],
        inputs = rooted(@goModuleInputs) & writerInputs,
        outputs = rooted(@[wazeroBinary]),
        scratchDirs = buildScratch.dirs,
        env = cgoEnv & buildScratch.env,
        toolIdentityRefs = goTools & @["git"],
        dependencyPolicy = automaticMonitorPolicy())

      # ---- Fixture edge --------------------------------------------------
      #
      # Module doc, "The wasm fixtures". The builders write each fixture
      # to a process-private temporary beside it and rename it into place,
      # and rustc writes its own temporaries there, so the two output
      # directories are the edge's declared write roots and the stamps and
      # ``.wasm`` files the outputs it must produce. The engine empties both
      # directories before every run (``removeBeforeRun``), so the outputs
      # it then finds are this run's: fixtures and stamps an earlier
      # ``just test`` left there can neither satisfy the declared outputs
      # nor let the builders skip a build.
      var fixtureOutputs = @[goldenFixtureDir / "stamp.txt",
                             rustFixtureDir / "rust_test.wasm",
                             rustFixtureDir / "rust_test.stamp"]
      for name in goldenFixtureNames:
        fixtureOutputs.add(goldenFixtureDir / (name & ".wasm"))
      let fixtureScratch = goScratch("test-fixtures")
      let fixtureCall = goTestUnderCensus("go-test-fixtures",
        fixtureCensus, ["-count=1", "-run", fixtureTestSelector,
          "./cmd/wazero"])
      let fixtures = buildAction("codetracer-wasm-recorder.go-test-fixtures",
        fixtureCall,
        deps = @[writerLibrary.id, censusBuild.id],
        inputs = rooted(@goModuleInputs & @["flake.lock",
          "tools/test-sdk/default.nix", "test_sdk_tools.nim"]) &
          writerInputs & @[censusBinary],
        outputs = rooted(fixtureOutputs) & @[censusResult("go-test-fixtures")],
        declaredOutputs = rooted(@[goldenFixtureDir, rustFixtureDir]),
        removeBeforeRun = rooted(@[goldenFixtureDir, rustFixtureDir]) &
          @[censusResult("go-test-fixtures")],
        scratchDirs = fixtureScratch.dirs,
        env = cgoEnv & fixtureScratch.env,
        toolIdentityRefs = goTestTools,
        dependencyPolicy = automaticMonitorPolicy())

      # ---- Root module tests ---------------------------------------------
      #
      # ``make test``'s first line, minus the two fixture tests the edge
      # above ran. It reads the fixtures (their stamps match, so nothing is
      # rebuilt), the writer and ``ct-print``.
      let rootScratch = goScratch("test-root")
      let rootCall = goTestUnderCensus("go-test-root", rootCensus,
        ["-timeout", "300s", "-count=1", "-skip", fixtureTestSelector,
          "./..."])
      let rootTests = buildAction("codetracer-wasm-recorder.go-test-root",
        rootCall,
        deps = @[writerLibrary.id, ctPrint.id, fixtures.id, censusBuild.id],
        inputs = rooted(@goModuleInputs & fixtureOutputs &
          @[ctPrintPath(nimRoot)]) & writerInputs & @[censusBinary],
        outputs = @[censusResult("go-test-root")],
        removeBeforeRun = @[censusResult("go-test-root")],
        scratchDirs = rootScratch.dirs,
        env = cgoEnv & rootScratch.env,
        toolIdentityRefs = goTestTools,
        dependencyPolicy = automaticMonitorPolicy())
      cgoEdges = @[fixtures, rootTests]

    discard collect("default", @[wazeroBuild])

    # ---- internal/version/testdata module tests ---------------------------
    #
    # ``make test``'s second line, in the nested module's directory. Cgo is
    # off: the module's one test links ``internal/version`` and the standard
    # library, no cgo package, so the dev shell's ``CGO_ENABLED=1`` changes
    # nothing about what it builds or runs, and with cgo off the edge needs
    # no C toolchain and runs on Windows too.
    let versionScratch = goScratch("test-version")
    let versionCall = goTestUnderCensus("go-test-version", versionCensus,
      ["-timeout", "300s", "-count=1", "./..."])
    let versionTests = buildAction(
      "codetracer-wasm-recorder.go-test-version", versionCall,
      deps = @[censusBuild.id],
      inputs = rooted(@goModuleInputs) & @[censusBinary],
      outputs = @[censusResult("go-test-version")],
      removeBeforeRun = @[censusResult("go-test-version")],
      scratchDirs = versionScratch.dirs,
      env = @[("CGO_ENABLED", "0")] & versionScratch.env,
      toolIdentityRefs = plainGoTools,
      cwdKind = acwdCustom, cwdCustomPath = "internal/version/testdata",
      dependencyPolicy = automaticMonitorPolicy())

    # ---- Fuzz-library tests ----------------------------------------------
    #
    # ``make test``'s third line: the fuzz harness's Go library, with cgo
    # off and the committed wasm binary it validates, in that module's
    # library directory. No ``-timeout``, as in the Makefile.
    #
    # Unlike the root module, the fuzz module does not vendor: its one
    # external module, ``github.com/rdleal/intervalst`` (which
    # ``internal/wasmdebug`` imports), is resolved from the module cache,
    # which ``just test`` finds already populated in the developer's
    # ``GOMODCACHE``. Here a separate edge fills an edge-owned module cache
    # with exactly what ``internal/integration_test/fuzz/go.sum`` names
    # (``go mod download`` verifies every module against it), and the test
    # edge reads that cache with downloads off.
    const fuzzModuleRoot = "internal/integration_test/fuzz"
    let fuzzModuleCache = root / goScratchRoot / "fuzz-module-cache"
    let downloadScratch = goScratch("fuzz-module-download")
    var downloadEnv: seq[(string, string)] = @[]
    for (name, value) in downloadScratch.env:
      if name notin ["GOMODCACHE", "GOPROXY"]:
        downloadEnv.add((name, value))
    downloadEnv.add(@[
      ("GOMODCACHE", fuzzModuleCache),
      ("GOPROXY", "https://proxy.golang.org"),
      # Writable cache files, so the engine can empty the cache before a
      # run (Go makes them read-only by default), and no go.mod/go.sum
      # rewrite.
      ("GOFLAGS", "-modcacherw -mod=readonly")])
    let downloadCall = publicCliCall(goSelector, goSelector, "",
      "codetracer-wasm-recorder.go-mod-download-fuzz", @[
        cliArgSeq("args", @["mod", "download"], kind = cpkPositional)])
    let fuzzModuleDownload = buildAction(
      "codetracer-wasm-recorder.go-mod-download-fuzz", downloadCall,
      inputs = rooted(@[fuzzModuleRoot / "go.mod", fuzzModuleRoot / "go.sum",
                        "go.mod"]),
      outputs = @[fuzzModuleCache /
        "cache/download/github.com/rdleal/intervalst/@v/v1.5.0.zip"],
      declaredOutputs = @[fuzzModuleCache],
      removeBeforeRun = @[fuzzModuleCache],
      scratchDirs = downloadScratch.dirs,
      env = downloadEnv,
      toolIdentityRefs = plainGoTools,
      cwdKind = acwdCustom, cwdCustomPath = fuzzModuleRoot,
      dependencyPolicy = automaticMonitorPolicy())

    let fuzzScratch = goScratch("test-fuzz-wazerolib")
    var fuzzEnv = @[("CGO_ENABLED", "0"),
                    ("WASM_BINARY_PATH", "testdata/test.wasm")]
    for (name, value) in fuzzScratch.env:
      if name != "GOMODCACHE":
        fuzzEnv.add((name, value))
    fuzzEnv.add(("GOMODCACHE", fuzzModuleCache))
    let fuzzCall = goTestUnderCensus("go-test-fuzz-wazerolib", fuzzCensus,
      ["-count=1", "./..."])
    let fuzzLibraryTests = buildAction(
      "codetracer-wasm-recorder.go-test-fuzz-wazerolib", fuzzCall,
      deps = @[fuzzModuleDownload.id, censusBuild.id],
      inputs = rooted(@goModuleInputs) & @[fuzzModuleCache, censusBinary],
      outputs = @[censusResult("go-test-fuzz-wazerolib")],
      removeBeforeRun = @[censusResult("go-test-fuzz-wazerolib")],
      scratchDirs = fuzzScratch.dirs,
      env = fuzzEnv,
      toolIdentityRefs = plainGoTools,
      cwdKind = acwdCustom,
      cwdCustomPath = "internal/integration_test/fuzz/wazerolib",
      dependencyPolicy = automaticMonitorPolicy())

    # ---- Detect-script test ----------------------------------------------
    #
    # ``just test-detect-trace-format``: ``bash
    # tests/detect-trace-format-test.sh``, which sources the dev shell's
    # ``scripts/detect-trace-format.sh`` against a scratch sibling and a stub
    # ``nimble`` and asserts which library it links. It works in a
    # ``mktemp -d`` directory under ``TMPDIR``, which is edge-owned scratch.
    let detectScratch = root / ".repro/build/detect-trace-format-test"
    let detectCall = publicCliCall("bash", "bash", "",
      "codetracer-wasm-recorder.test-detect-trace-format", @[
        cliArgSeq("args", @["tests/detect-trace-format-test.sh"],
          kind = cpkPositional)])
    let detectTest = buildAction(
      "codetracer-wasm-recorder.test-detect-trace-format", detectCall,
      inputs = rooted(@["tests/detect-trace-format-test.sh",
        "scripts/detect-trace-format.sh"]),
      scratchDirs = @[detectScratch],
      env = @[("TMPDIR", detectScratch)],
      toolIdentityRefs = @["bash", "find", "head", "cut", "mkdir", "ln",
        "basename", "uname", "cat", "dirname", "mktemp", "rm", "chmod",
        "touch", "grep", "cmp"],
      dependencyPolicy = automaticMonitorPolicy(), cacheable = false)

    discard collect("test", cgoEdges & @[versionTests, fuzzLibraryTests,
                                         detectTest])
