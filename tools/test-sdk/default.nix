# The compiler SDK the reprobuild graph (`repro.nim`) builds and tests this
# repository with, read from this repository's committed `flake.lock`: the
# same Go, Rust (with the `wasm32-wasip1` standard library) and native C
# compiler that `shell.nix` puts in the dev shell, so `repro build` /
# `repro test` and `just build` / `just test` compile with one toolchain.
#
# The C compiler is a Nix compiler wrapper that also carries the pinned zstd
# headers, library directory and rpath. cgo links the trace writer with
# `-lzstd` (tracewriter/ctfs_writer.go), and the writer library itself is
# compiled with the same wrapper, so both link one zstd. `cc-ldflags` holds
# raw linker flags: the wrapper adds `-Wl,` itself, so `-rpath` is written
# bare.
#
# This is SDK provisioning only. Every compilation and test stays a typed
# edge in `repro.nim`.
{
  system ? builtins.currentSystem,
}:
let
  lock = builtins.fromJSON (builtins.readFile ../../flake.lock);
  inputs = lock.nodes.${lock.root}.inputs;
  sourceFor =
    name:
    let
      key = inputs.${name};
    in
    assert builtins.isString key;
    assert lock.nodes.${key}.locked.type == "github";
    builtins.fetchTree lock.nodes.${key}.locked;
  pkgs = import (sourceFor "nixpkgs").outPath { inherit system; };
  fenix = import (sourceFor "fenix").outPath { inherit system pkgs; };
  rust = fenix.combine [
    fenix.stable.cargo
    fenix.stable.rustc
    fenix.targets.wasm32-wasip1.stable.rust-std
  ];
  cc = pkgs.wrapCCWith {
    cc = pkgs.stdenv.cc.cc;
    nixSupport = {
      cc-cflags = "-I${pkgs.lib.getDev pkgs.zstd}/include";
      cc-ldflags = "-L${pkgs.lib.getLib pkgs.zstd}/lib -rpath ${pkgs.lib.getLib pkgs.zstd}/lib";
    };
  };
in
assert builtins.elem system [
  "x86_64-linux"
  "aarch64-linux"
  "x86_64-darwin"
  "aarch64-darwin"
];
pkgs.symlinkJoin {
  name = "codetracer-wasm-recorder-test-sdk";
  paths = [
    pkgs.go_1_24
    rust
    cc
  ];
}
