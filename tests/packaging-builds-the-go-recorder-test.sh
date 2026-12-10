#!/usr/bin/env bash
# Regression test: every OS-package recipe under `packaging/` builds this
# repository the way it is actually built — with Go, from `./cmd/wazero` —
# and installs the recorder as `codetracer-wasm-recorder`.
#
# This repository is a Go module (`go.mod`; there is no `Cargo.toml` or
# `Cargo.lock`). The recipes were generated from a template written for the
# Rust recorders, so `packaging/build-all.sh`, the Arch `PKGBUILD` and the
# Homebrew `head` build ran `cargo build`, and `packaging/nix/default.nix`
# was a `rustPlatform.buildRustPackage` reading `src + "/Cargo.lock"`. None
# of them could produce a package. `build-all.sh` hid the Nix failure behind
# a warning and exit 0.
#
# Each leg builds a package from a copy of the working tree, installs it into
# an empty prefix, and checks that the prefix holds exactly the recorder
# binary under the conventional name and that the installed binary runs a
# WASI module. Legs are independent; every failure is reported, then the
# script exits 1. A leg whose tool is missing FAILS — it is not skipped —
# so a green run always means every requested leg really ran.
#
# Usage:
#   bash tests/packaging-builds-the-go-recorder-test.sh [leg ...]
#
# Legs (default: all):
#   recipes    no recipe invokes Cargo or reads a Cargo.lock      (git)
#   build-all  packaging/build-all.sh → .deb → dpkg-deb -x       (go, dpkg-deb)
#   aur        PKGBUILD build()/check()/package() into $pkgdir   (go, bash)
#   nix        nix-build packaging/nix → $out                     (nix-build, <nixpkgs>)

set -uo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
BIN_NAME=codetracer-wasm-recorder
WASM="$REPO_ROOT/cmd/wazero/testdata/wasi_arg.wasm"

LEGS=("$@")
if [[ ${#LEGS[@]} -eq 0 ]]; then
  LEGS=(recipes build-all aur nix)
fi

WORK="$(mktemp -d)"
trap 'chmod -R u+w "$WORK" 2>/dev/null; rm -rf "$WORK"' EXIT

FAILURES=()
fail() {
  echo "FAIL [$1]: $2" >&2
  FAILURES+=("$1: $2")
}

require_tool() { # leg tool
  if ! command -v "$2" >/dev/null 2>&1; then
    fail "$1" "'$2' is not on PATH, so this leg cannot run"
    return 1
  fi
}

# Copy the working tree (tracked and untracked-but-not-ignored files, which
# is what a release tarball of this commit would contain) to $1, so no leg
# writes build output into the checkout.
copy_tree() {
  mkdir -p "$1"
  # The inner `sh -c` drops files deleted from the working tree but still in
  # the index; its `$1` is the inner shell's argument, hence single quotes.
  # shellcheck disable=SC2016
  (cd "$REPO_ROOT" && git ls-files -z --cached --others --exclude-standard \
    | xargs -0 -I{} sh -c 'test -e "$1" && printf "%s\0" "$1"' _ {} \
    | tar --null -T - -cf -) | tar -xf - -C "$1"
}

# assert_installed <leg> <prefix> <bindir-relative-to-prefix>
#
# The prefix holds the recorder under its conventional name and nothing else
# under the bin directory, and the installed binary runs a WASI module.
assert_installed() {
  local leg="$1" prefix="$2" bindir="$2/$3"
  local exe="$bindir/$BIN_NAME"
  if [[ ! -d "$bindir" ]]; then
    fail "$leg" "nothing was installed into $3 (prefix: $(cd "$prefix" 2>/dev/null && find . -type f | head -20 | tr '\n' ' '))"
    return
  fi
  local listing
  listing="$(ls -A "$bindir")"
  if [[ "$listing" != "$BIN_NAME" ]]; then
    fail "$leg" "$3 should hold exactly '$BIN_NAME', holds: $(echo "$listing" | tr '\n' ' ')"
  fi
  if [[ ! -x "$exe" ]]; then
    fail "$leg" "$3/$BIN_NAME is missing or not executable"
    return
  fi
  local out
  if ! out="$("$exe" version 2>&1)" || [[ -z "$out" ]]; then
    fail "$leg" "'$BIN_NAME version' failed or printed nothing: $out"
  fi
  # The module copies its arguments to stdout, NUL-terminated.
  if ! out="$("$exe" run "$WASM" packaged-recorder-runs 2>&1 | tr '\0' ' ')"; then
    fail "$leg" "'$BIN_NAME run wasi_arg.wasm' exited non-zero: $out"
  elif [[ "$out" != *packaged-recorder-runs* ]]; then
    fail "$leg" "'$BIN_NAME run wasi_arg.wasm' did not echo its argument: $out"
  else
    echo "ok   [$leg] $3/$BIN_NAME is installed and runs a WASI module"
  fi
}

leg_recipes() {
  # The premise: this is a Go module with no Cargo manifest at its root.
  if [[ ! -f "$REPO_ROOT/go.mod" || -e "$REPO_ROOT/Cargo.toml" ]]; then
    fail recipes "premise broken: expected go.mod and no Cargo.toml at the root"
  fi
  local hits
  hits="$(cd "$REPO_ROOT" && git grep -n -I \
    -e 'cargo build' -e 'cargo test' -e buildRustPackage -e 'Cargo\.lock' \
    -e 'target/release' \
    -- packaging/ .github/workflows/publish-deb.yml .github/workflows/publish-rpm.yml \
    | grep -v -E '^[^:]+:[0-9]+:[[:space:]]*#')"
  # (Comment lines are dropped: the recipes explain why they do not use the
  # Cargo template, and a comment builds nothing.)
  if [[ -n "$hits" ]]; then
    fail recipes "packaging still builds with Cargo:"$'\n'"$hits"
  else
    echo "ok   [recipes] no packaging recipe invokes Cargo"
  fi
}

leg_build_all() {
  require_tool build-all go || return
  require_tool build-all dpkg-deb || return
  local tree="$WORK/build-all/tree"
  copy_tree "$tree"
  local log="$WORK/build-all/log"
  if ! (cd "$tree" && env -u CT_RECORDER_BINARY CT_PACKAGING_CHANNELS=deb \
    bash packaging/build-all.sh) >"$log" 2>&1; then
    fail build-all "packaging/build-all.sh failed:"$'\n'"$(tail -n 15 "$log")"
    return
  fi
  local debs=("$tree"/packaging/dist/deb/*.deb)
  if [[ ${#debs[@]} -ne 1 || ! -f "${debs[0]}" ]]; then
    fail build-all "expected one .deb under packaging/dist/deb, found: ${debs[*]}"
    return
  fi
  local prefix="$WORK/build-all/prefix"
  mkdir -p "$prefix"
  if ! dpkg-deb -x "${debs[0]}" "$prefix"; then
    fail build-all "dpkg-deb -x ${debs[0]} failed"
    return
  fi
  assert_installed build-all "$prefix" usr/bin
}

leg_aur() {
  require_tool aur go || return
  local pkgver
  pkgver="$(sed -n 's/^pkgver=//p' "$REPO_ROOT/packaging/aur/PKGBUILD")"
  local srcdir="$WORK/aur/src" pkgdir="$WORK/aur/pkg"
  copy_tree "$srcdir/$BIN_NAME-$pkgver"
  mkdir -p "$pkgdir"
  local log="$WORK/aur/log"
  # What makepkg does, minus fetching the release tarball: source the
  # PKGBUILD, then run its build(), check() and package() with srcdir and
  # pkgdir set. `set -e` per function, as makepkg runs them.
  if ! (
    cd "$srcdir" || exit 1
    export srcdir pkgdir
    # shellcheck disable=SC1091
    source "$REPO_ROOT/packaging/aur/PKGBUILD"
    for fn in build check package; do
      if declare -F "$fn" >/dev/null; then
        (set -e; cd "$srcdir"; "$fn") || { echo "PKGBUILD $fn() failed" >&2; exit 1; }
      fi
    done
  ) >"$log" 2>&1; then
    fail aur "PKGBUILD failed:"$'\n'"$(tail -n 15 "$log")"
    return
  fi
  assert_installed aur "$pkgdir" usr/bin
}

leg_nix() {
  require_tool nix nix-build || return
  local tree="$WORK/nix/tree"
  copy_tree "$tree"
  local out="$WORK/nix/result" log="$WORK/nix/log"
  if ! nix-build "$tree/packaging/nix/default.nix" \
    --arg srcOverride "$tree" --out-link "$out" >"$log" 2>&1; then
    fail nix "nix-build packaging/nix failed:"$'\n'"$(tail -n 15 "$log")"
    return
  fi
  assert_installed nix "$out" bin
}

for leg in "${LEGS[@]}"; do
  case "$leg" in
    recipes) leg_recipes ;;
    build-all) leg_build_all ;;
    aur) leg_aur ;;
    nix) leg_nix ;;
    *) fail "$leg" "unknown leg" ;;
  esac
done

if [[ ${#FAILURES[@]} -ne 0 ]]; then
  echo "${#FAILURES[@]} packaging leg(s) failed" >&2
  exit 1
fi
echo "all packaging legs passed: ${LEGS[*]}"
