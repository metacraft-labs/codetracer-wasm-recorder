# Nix derivation for codetracer-wasm-recorder.
#
# Per CodeTracer Launcher §11 (M11), this is a *recorder-only*
# derivation. The `ct` launcher itself ships via the M9
# packaging/nix/default.nix in the codetracer-launcher repo.
#
# This recorder is a Go program (go.mod; the main package is
# `cmd/wazero`), so it is built with `buildGoModule` through the repository's
# own `wazero.nix`, the same expression the flake's `packages.default` uses,
# and installed as `codetracer-wasm-recorder`. The M11 template this file was
# first generated from emits `rustPlatform.buildRustPackage` over a
# `Cargo.lock`, which this repository does not have: do not regenerate it
# from that template.
#
# Usage:
#
#   nix-build packaging/nix/default.nix --arg srcOverride ./.
#   ./result/bin/codetracer-wasm-recorder version
#
# The trace writer: `run --out-dir` needs the CTFS writer, which links the
# codetracer-trace-format-nim C library. Pass it as
# `codetracer-trace-format-nim` (its flake's `packages.trace-writer-ffi`) for
# a recording-capable binary. Without it the binary runs modules but its stub
# writer refuses to record (see wazero.nix).

{
  pkgs ? import <nixpkgs> { },
  lib ? pkgs.lib,
  fetchFromGitHub ? pkgs.fetchFromGitHub,
  # When `srcOverride` is set the build uses the supplied source tree;
  # otherwise it fetches from the public repo at the pinned tag.
  # Source-tree override is the path Nix-based CI takes (it already
  # has the checkout).
  srcOverride ? null,
  version ? "0.1.0",
  # The CTFS trace writer's C FFI; see above.
  codetracer-trace-format-nim ? null,
}:

let
  # A local checkout is copied without its VCS metadata, `result` links, or
  # the output `packaging/build-all.sh` writes under packaging/dist.
  cleanCheckout =
    path:
    lib.cleanSourceWith {
      src = lib.cleanSource path;
      filter = name: type: !(type == "directory" && lib.hasSuffix "/packaging/dist" name);
    };

  src =
    if srcOverride == null then
      fetchFromGitHub {
        owner = "metacraft-labs";
        repo = "codetracer-wasm-recorder";
        rev = "v${version}";
        # The publish workflow rewrites this placeholder before
        # tagging. When building locally pass `srcOverride = ./.;`.
        sha256 = lib.fakeSha256;
      }
    else if builtins.isPath srcOverride then
      cleanCheckout srcOverride
    else
      srcOverride;
in
import ../../wazero.nix {
  inherit pkgs src version;
  inherit codetracer-trace-format-nim;
  pname = "codetracer-wasm-recorder";
  binaryName = "codetracer-wasm-recorder";
  meta = with lib; {
    description = "CodeTracer recorder for WebAssembly modules (wazero engine)";
    homepage = "https://github.com/metacraft-labs/codetracer-wasm-recorder";
    license = licenses.asl20;
    platforms = platforms.unix;
    mainProgram = "codetracer-wasm-recorder";
  };
}
