default:
    @just --list

alias t := test
alias fmt := format

# The census `just test` holds the main module's suite to (see the `test`
# recipe). The packages whose skips fail the run: the recorder CLI, where the
# golden, boundary-log and Stylus replay tests live, and the Stylus host-hook
# harness. The required tests: the golden suite and the Stylus host-trace
# tests, the ones the recorder's support claims rest on. The two packages
# allowed to run no test hold only benchmarks (`go list` finds no Test,
# Example or Fuzz function in their test files).
census_module := "github.com/tetratelabs/wazero"
census_args := "-allow-no-tests " + census_module + "/internal/integration_test/libsodium" + \
    " -allow-no-tests " + census_module + "/internal/integration_test/stdlibs" + \
    " -no-skips " + census_module + "/cmd/wazero" + \
    " -no-skips " + census_module + "/internal/stylus" + \
    " -require TestRecorderGoldenControlFlow" + \
    " -require TestRecorderGoldenNestedCalls" + \
    " -require TestRecorderGoldenCollections" + \
    " -require TestRecorderGoldenPanicPath" + \
    " -require TestRecorderColumnAwareSteps" + \
    " -require TestRecorderColumnAwareMultipleStatementsPerLine" + \
    " -require TestRecorderGoldenFixturesBuild" + \
    " -require TestASubstitutedBinaryFailsHostTraceConformance" + \
    " -require TestAReplayWithNothingToCompareIsNotReportedAsConforming" + \
    " -require TestVerifyStylusReplayStillPasses" + \
    " -require TestVerifyStylusWithoutOutDirDoesNotPanic" + \
    " -require TestVerifyStylusEntrypointFailureExitsNonZero" + \
    " -require TestVerifyStylusModuleWithoutEntrypointIsRefused" + \
    " -require TestInstantiateReportsWhyAnEventIsNotAnObject" + \
    " -require TestAHostCallWithTheSameNameAndDifferentArgumentsFailsConformance" + \
    " -require TestPayForMemoryGrowMatchesBothRecordedWidthsByValue" + \
    " -require TestStorageFlushCacheRecordsItsFlagAsABoolean" + \
    " -require TestUnconsumedEventsAtExitFailConformance" + \
    " -require TestAReplayThatComparesNothingIsUnverified"

# Build wazero binary (the OPEN artifact)
build:
    go build -o wazero ./cmd/wazero

# --- Replay snapshots: the two build variants -------------------------------
#
# `WASM-Replay-Snapshots-And-Slices.md` §9 splits snapshot derivation and
# seeking out as a commercial capability, produced from this same source tree
# behind the `ctsnapshots` build tag.  Correctness is open: the artifact
# `just build` produces replays and materialises every recording completely,
# including one whose `.ct` already carries snapshot namespaces (it reads and
# ignores them).  What it does not do is seek.
#
# The `internal/wasmsnapshot` package is reachable from `cmd/wazero` only
# through `cmd/wazero/snapshots.go`, which carries the tag — so the open
# binary does not link the derivation or seek logic at all.

# Build the snapshot-deriving (commercial) wazero binary.
build-snapshots:
    go build -tags ctsnapshots -o wazero-snapshots ./cmd/wazero

# Build both release artifacts.
build-all-variants: build build-snapshots

# Run the test suite against the snapshot-deriving build.  The open build's
# suite is `just test`; both must pass, and CI should exercise both.
test-snapshots:
    go test -tags ctsnapshots ./cmd/wazero/... ./internal/wasmsnapshot/... ./internal/boundarylog/... ./internal/ctfs/... ./internal/ctfsffi/... ./internal/xxh3/...

# Both build variants, tested.
test-all-variants: test test-snapshots

# Run all Go tests, then the shell checks that do not belong in `go test`:
# the dev shell's trace-writer link, and the spec/libsodium download recipes
# under a GitHub contents-API rate limit.
#
# The main module's suite runs through `internal/testing/gotestcensus`,
# because `go test ./...` reports "ok" for a package whose tests all
# skipped. The golden and Stylus tests skip when `ct-print` is missing (the
# one audit-approved skip, for checkouts outside the workspace), so a run
# that lost `ct-print` would pass while testing none of them. Here a skip in
# those packages fails the run, and the tests that carry the recorder's
# claims are required by name, so deleting or renaming one fails it too.
# `make test` (the upstream wazero workflow's entry, which builds no
# `ct-print`) keeps plain `go test`.
test:
    go run ./internal/testing/gotestcensus {{ census_args }} \
        -- go test -json -timeout 300s ./...
    make test.submodules
    just test-detect-trace-format
    just test-download-without-anon-api

# `scripts/detect-trace-format.sh` rebuilds a stale trace-writer library and
# hands the linker exactly the one it chose.
test-detect-trace-format:
    bash tests/detect-trace-format-test.sh

# The spec-test and libsodium download recipes must still fetch their pinned
# files when api.github.com answers with the anonymous rate-limit object.
# Fixtures only: the curl shim never reaches the network.
test-download-without-anon-api:
    bash tests/download-without-anon-api-test.sh

# Run the tracewriter package tests: the CTFS writer's, which are cgo-only
# (`//go:build cgo`) because the writer links the codetracer-trace-format-nim
# C ABI, so cgo is on explicitly and the dev shell supplies the writer library
# (`scripts/detect-trace-format.sh`).  `go test` passes on "[no test files]"
# (all a cgo-less run of this package finds) or "no tests to run", so the run
# goes through `internal/testing/gotestcensus`, which fails unless exactly
# these tests ran and passed.  The recipe name predates the Rust FFI writer's
# removal (2026-05-08) and is kept so external CI does not break.
test-tracewriter-go:
    CGO_ENABLED=0 go run ./internal/testing/gotestcensus \
        -expect TestCtfsWriterStoresEveryEventKindExactly \
        -expect TestCtfsWriterRefusesAnUnassignedEventKind \
        -- env CGO_ENABLED=1 go test -json -count=1 ./tracewriter/

# Retained so older wrappers / docs that invoke `just test-tracewriter` keep
# working; it runs the same tests as `test-tracewriter-go`.
test-tracewriter: test-tracewriter-go

# Verify the CLI matches the conventions in
# `codetracer-specs/Recorder-CLI-Conventions.md` (no `--format`, env-var
# fallback, `ct print` mention, etc.).  See
# `tests/verify-cli-convention-no-silent-skip.sh` for the assertion list.
verify-cli-convention:
    bash tests/verify-cli-convention-no-silent-skip.sh

# Build every OS-package recipe under packaging/ (build-all.sh's .deb, the
# Arch PKGBUILD, the Nix derivation), install each into an empty prefix and
# run the installed `codetracer-wasm-recorder`. Needs go, dpkg-deb and
# nix-build with a `<nixpkgs>`; a leg whose tool is missing fails rather than
# skips. Pass leg names to run a subset (see the script's header).
test-packaging *LEGS:
    bash tests/packaging-builds-the-go-recorder-test.sh {{ LEGS }}

# Lint Go code
lint-go:
    go vet -stdmethods=false ./...

# Lint Nix files
lint-nix:
    find . -name '*.nix' -not -path './vendor/*' -print0 | xargs -0 nixfmt --check

# Lint all code
lint: lint-go lint-nix

# Format Go code
format-go:
    gofmt -w .

# Format Nix files
format-nix:
    find . -name '*.nix' -not -path './vendor/*' -print0 | xargs -0 nixfmt

# Format all code
format: format-go format-nix

# Run all local checks (lint + tracewriter tests + CLI convention).
check-all: lint test-tracewriter verify-cli-convention

# Verify the Nix flake builds successfully
nix-build:
    nix build .#default

# Run cross-repo integration tests against sibling codetracer repo
cross-test *ARGS:
    bash scripts/run-cross-repo-tests.sh {{ ARGS }}

# Do the committed boundary-log vectors still describe the producer?
#
# The recordings under `cmd/wazero/testdata/boundary-log/` are captured
# output of a pipeline living in the sibling repos — this repo replays
# recordings, it does not make them — so they are committed rather than
# produced, and `just test` needs no sibling. What used to be missing is
# anything that noticed when the capture stopped being true: the sibling's
# parity-corpus regenerator simply *copied* fresh recordings in, so the two
# repos agreed by construction and kept agreeing after the producer moved.
#
# This records the same demos from the sibling's current tree and compares
# what the recordings mean — every crossing, its values, and the format
# witness. Needs a `codetracer` checkout (or `CODETRACER_ROOT`); it fails
# rather than skipping when it cannot run.
verify-vectors:
    bash scripts/verify-vectors-against-producer.sh
# --- M13: Packaging UX Standardization ---
# These recipes implement Repo-Requirements.md §2.5. The OS-packaged
# recorders share a uniform packaging surface: `bump-version` rewrites
# Cargo.toml + packaging/recorder-metadata.yml; `build-package` shells
# out to packaging/build-all.sh with the requested channel selector;
# `verify-package` introspects the produced artifact.
#
# The shebang recipes below let Just hand the recipe body to the
# interpreter verbatim — Just's `{{...}}` interpolation still runs
# (so the `component` / `channel` arguments are substituted) but no
# other token in the body is parsed by Just.

# Bump the version in Cargo.toml + packaging/recorder-metadata.yml.
# Argument: major | minor | patch | MAJOR.MINOR.PATCH
bump-version component:
    #!/usr/bin/env python3
    import re, pathlib
    component = "{{component}}"
    root = pathlib.Path(".").resolve()
    cargo = root / "Cargo.toml"
    metadata = root / "packaging" / "recorder-metadata.yml"

    def current():
        if cargo.exists():
            m = re.search(r'^version\s*=\s*"(\d+\.\d+\.\d+)"', cargo.read_text(), re.MULTILINE)
            if m:
                return m.group(1)
        if metadata.exists():
            m = re.search(r'^\s*version:\s*(\d+\.\d+\.\d+)', metadata.read_text(), re.MULTILINE)
            if m:
                return m.group(1)
        return "0.1.0"

    def bump(c, v):
        if re.match(r'^\d+\.\d+\.\d+$', c):
            return c
        a, b, p = map(int, v.split("."))
        if c == "major":
            return f"{a+1}.0.0"
        if c == "minor":
            return f"{a}.{b+1}.0"
        if c == "patch":
            return f"{a}.{b}.{p+1}"
        raise SystemExit(f"unknown component {c!r}")

    cur = current()
    new = bump(component, cur)
    print(f"[bump-version] {cur} -> {new}")
    if cargo.exists():
        text = cargo.read_text()
        text = re.sub(r'(^version\s*=\s*")\d+\.\d+\.\d+(")', rf'\g<1>{new}\g<2>', text, count=1, flags=re.MULTILINE)
        cargo.write_text(text)
    if metadata.exists():
        text = metadata.read_text()
        text = re.sub(r'(^\s*version:\s*)\d+\.\d+\.\d+', rf'\g<1>{new}', text, count=1, flags=re.MULTILINE)
        metadata.write_text(text)

# Build a release artifact for the given channel.
# Channels: homebrew nix aur deb rpm scoop chocolatey
build-package channel:
    CT_PACKAGING_CHANNELS={{channel}} bash packaging/build-all.sh

# Verify the artifact produced by `build-package <channel>`.
# Set CT_VERIFY_STRICT=1 to fail when a verification tool is missing
# (default: SKIP with a warning so laptop runs don't break).
verify-package channel:
    #!/usr/bin/env python3
    import json, os, re, shutil, subprocess, sys
    from pathlib import Path
    ch = "{{channel}}"
    root = Path(".").resolve()
    pkg = root / "packaging"
    strict = os.environ.get("CT_VERIFY_STRICT") == "1"

    def skip(tool):
        if shutil.which(tool):
            return False
        if strict:
            print(f"::error::tool {tool} required in strict mode")
            sys.exit(1)
        print(f"[verify] SKIP: {tool} not on PATH")
        return True

    if ch == "homebrew":
        formula = next(pkg.glob("homebrew/*.rb"), None)
        if formula is None:
            print("::error::no homebrew formula"); sys.exit(1)
        if not skip("ruby"):
            subprocess.run(["ruby", "-c", str(formula)], check=True, capture_output=True)
        print(f"[verify] homebrew {formula.name} OK")
    elif ch == "nix":
        drv = pkg / "nix" / "default.nix"
        if not drv.exists():
            print("::error::no nix derivation"); sys.exit(1)
        if not skip("nix-instantiate"):
            subprocess.run(["nix-instantiate", "--eval", "-E", f"builtins.pathExists {drv}"], check=True, capture_output=True)
        print(f"[verify] nix {drv.name} OK")
    elif ch == "aur":
        pkgbuild = pkg / "aur" / "PKGBUILD"
        if not pkgbuild.exists():
            print("::error::no PKGBUILD"); sys.exit(1)
        subprocess.run(["bash", "-n", str(pkgbuild)], check=True)
        print(f"[verify] aur {pkgbuild.name} OK")
    elif ch == "deb":
        deb_dir = pkg / "dist" / "deb"
        debs = list(deb_dir.glob("*.deb")) if deb_dir.exists() else []
        if not debs:
            print("[verify] no deb yet — run `just build-package deb` first")
            sys.exit(1 if strict else 0)
        if not skip("dpkg-deb"):
            for d in debs:
                subprocess.run(["dpkg-deb", "-I", str(d)], check=True, capture_output=True)
                print(f"[verify] deb {d.name} OK")
    elif ch == "rpm":
        rpm_dir = pkg / "dist" / "rpm"
        rpms = list(rpm_dir.glob("*.rpm")) if rpm_dir.exists() else []
        if not rpms:
            print("[verify] no rpm yet — run `just build-package rpm` first")
            sys.exit(1 if strict else 0)
        if not skip("rpm"):
            for r in rpms:
                subprocess.run(["rpm", "-qpi", str(r)], check=True, capture_output=True)
                print(f"[verify] rpm {r.name} OK")
    elif ch == "scoop":
        sf = next(pkg.glob("scoop/*.json"), None)
        if sf is None:
            print("::error::no scoop manifest"); sys.exit(1)
        data = json.loads(sf.read_text())
        for k in ("version", "bin"):
            if k not in data:
                print(f"::error::scoop manifest missing {k}"); sys.exit(1)
        print(f"[verify] scoop {sf.name} OK")
    elif ch == "chocolatey":
        import xml.etree.ElementTree as ET
        nuspec = next(pkg.glob("chocolatey/*.nuspec"), None)
        if nuspec is None:
            print("::error::no nuspec"); sys.exit(1)
        tree = ET.parse(nuspec)
        root_el = tree.getroot()
        ns_m = re.match(r"\{.*\}", root_el.tag)
        ns = ns_m.group(0) if ns_m else ""
        meta = root_el.find(f"{ns}metadata")
        for field in ("id", "version", "authors", "description"):
            if meta is None or meta.find(f"{ns}{field}") is None:
                print(f"::error::nuspec missing {field}"); sys.exit(1)
        print(f"[verify] chocolatey {nuspec.name} OK")
    else:
        print(f"::error::unknown channel {ch!r}"); sys.exit(1)

# Per-channel build shortcuts.
build-homebrew:
    just build-package homebrew

build-nix:
    just build-package nix

build-aur:
    just build-package aur

build-deb:
    just build-package deb

build-rpm:
    just build-package rpm

build-scoop:
    just build-package scoop

build-chocolatey:
    just build-package chocolatey

# Per-channel verify shortcuts.
verify-homebrew:
    just verify-package homebrew

verify-nix:
    just verify-package nix

verify-aur:
    just verify-package aur

verify-deb:
    just verify-package deb

verify-rpm:
    just verify-package rpm

verify-scoop:
    just verify-package scoop

verify-chocolatey:
    just verify-package chocolatey

# Entering the dev shell from another git repository must write nothing there.
# Runs `nix develop`, so it is not part of the in-shell test recipes.
test-dev-shell:
    bash tests/test_dev_shell_writes_nothing_elsewhere.sh
