#!/usr/bin/env bash
#
# Build the codetracer-wasm-recorder binary for packaging.
#
# This repository is a Go module: the recorder is the `cmd/wazero` main
# package, and every package channel installs it as
# `codetracer-wasm-recorder` (packaging/recorder-metadata.yml `binary-name`).
# This script is the one place that knows how to turn the source tree into
# that binary, so `build-all.sh`, the Arch PKGBUILD and the deb/rpm publish
# workflows cannot drift apart. (The Nix derivation builds through
# `wazero.nix` instead, which is `buildGoModule` over the same package.)
#
# Usage:
#   packaging/build-recorder.sh <output-path>
#
# The trace writer:
#   Recording (`run --out-dir`) needs the CTFS writer, which is cgo and links
#   the codetracer-trace-format-nim C library (tracewriter/ctfs_writer.go).
#   Inside the dev shell (`nix develop`), scripts/detect-trace-format.sh has
#   already exported CGO_ENABLED=1 and the CGO_* flags pointing at it, and the
#   binary built here records.
#
#   With CGO_ENABLED unset, cgo is turned OFF rather than left to Go's
#   default: Go enables cgo whenever a C compiler is present, and the writer
#   then fails to compile for want of its header. The non-cgo binary runs
#   modules but its stub writer (tracewriter/ctfs_writer_stub.go) refuses
#   every `--out-dir` run — this is said on stderr, never silently.
#
#   CT_RECORDER_REQUIRE_WRITER=1 turns that into an error: a release build
#   must never ship a recorder that cannot record.
#
# Environment honoured: CGO_ENABLED, CGO_CFLAGS, CGO_LDFLAGS, GOFLAGS (the
# caller's flags are kept; `-trimpath -mod=vendor` are added), GOOS/GOARCH.

set -euo pipefail

if [[ $# -ne 1 || -z "$1" ]]; then
  echo "usage: $0 <output-path>" >&2
  exit 2
fi

OUT="$1"
REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
# The Go main package of the recorder. `just build` builds the same package
# (as ./wazero, the development artefact).
MAIN_PACKAGE=./cmd/wazero

if ! command -v go >/dev/null 2>&1; then
  echo "::error::go is not on PATH; the recorder is a Go program (go.mod)" >&2
  exit 1
fi

if [[ -z "${CGO_ENABLED:-}" ]]; then
  export CGO_ENABLED=0
fi

if [[ "$CGO_ENABLED" != 1 ]]; then
  if [[ "${CT_RECORDER_REQUIRE_WRITER:-}" == 1 ]]; then
    echo "::error::CT_RECORDER_REQUIRE_WRITER=1 but CGO_ENABLED=$CGO_ENABLED:" \
      "the CTFS trace writer would not be linked. Build inside the dev shell" \
      "(nix develop), which links it from codetracer-trace-format-nim." >&2
    exit 1
  fi
  echo "::warning::CGO_ENABLED=$CGO_ENABLED: building WITHOUT the CTFS trace" \
    "writer. The binary runs modules but refuses \`run --out-dir\`. Build" \
    "inside the dev shell (nix develop) for a recording-capable binary." >&2
fi

# Resolve the output against the caller's directory before the build below
# changes into the repository root.
mkdir -p "$(dirname -- "$OUT")"
OUT="$(cd -- "$(dirname -- "$OUT")" && pwd)/$(basename -- "$OUT")"

# -mod=vendor: the dependencies are committed under vendor/, so the build
#   needs no module proxy (package builders such as makepkg and Nix run
#   offline) and cannot pick up anything but the pinned versions.
# -trimpath: no builder paths in the binary, so builds are reproducible.
(
  cd "$REPO_ROOT"
  export GOFLAGS="${GOFLAGS:+$GOFLAGS }-trimpath -mod=vendor"
  go build -o "$OUT" "$MAIN_PACKAGE"
)

echo "[build-recorder] built $OUT (CGO_ENABLED=$CGO_ENABLED)"
