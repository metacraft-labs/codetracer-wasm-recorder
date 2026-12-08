{
  pkgs,
  self',
  inputs',
  preCommit,
  # Runs a snippet only inside this repository; see flake.nix.
  ownRepoOnly,
  installGitHooks,
  # The Go toolchain. The default shell carries the current Go
  # (`go_1_24`, the upstream workflows' GO_VERSION); the `go-floor` shell
  # in flake.nix passes wazero's floor Go (go.mod's `go 1.22.0`) here, so
  # the upstream workflows' floor legs run in the same shell with only Go
  # swapped.
  go ? pkgs.go_1_24,
  # The Rust toolchain. `null` selects the pinned stable one below; the
  # `fuzz` shell passes a nightly one, which `cargo fuzz` requires.
  rustToolchain ? null,
  # Tools only a specialised shell adds (the `fuzz` shell's cargo-fuzz).
  extraPackages ? [ ],
  # Shared libraries a specialised shell's programs load at run time and that
  # nothing else puts on the loader path: the `fuzz` shell's libFuzzer
  # targets link libstdc++ without an rpath to it.
  runtimeLibraries ? [ ],
}:
let
  # Rust toolchain for building the FFI library from the sibling
  # codetracer-trace-format repo (requires cargo), and for compiling
  # the `cmd/wazero/testdata/recorder-golden/*.rs` fixtures to
  # wasm32-wasip1 during `go test`.
  #
  # `wasm32-wasip1` rust-std comes from the same pinned fenix `stable`
  # channel as `rustc` itself, so the fixture compiler — and therefore
  # the DWARF the recorder's stepping assertions read — is a property
  # of `flake.lock`, not of whatever rustup happened to be on the
  # builder's PATH.  Bumping the fenix input moves both together.
  rust-toolchain =
    if rustToolchain != null then
      rustToolchain
    else
      with inputs'.fenix.packages;
      combine [
        stable.cargo
        stable.rustc
        targets.wasm32-wasip1.stable.rust-std
      ];
in
with pkgs;
mkShell {

  hardeningDisable = [ "all" ];

  # The CTFS writer links `-lzstd` (tracewriter/ctfs_writer.go). The library
  # comes from this flake's pinned nixpkgs, as it does in `wazero.nix`;
  # scripts/detect-trace-format.sh folds it into CGO_LDFLAGS. It used to
  # resolve `<nixpkgs>` with `nix-build`, which needs a NIX_PATH channel: a CI
  # runner without one linked with no zstd at all ("cannot find -lzstd").
  CODETRACER_WASM_ZSTD_LIB_DIR = "${zstd.out}/lib";

  packages = [

    go
    go-tools
    golangci-lint

    wabt
    killall

    rust-toolchain
    pkg-config
    capnproto
    delve
    emscripten
    binaryen
    llvm
    just
    prek
    # `just lint-nix`. From the pinned nixpkgs, so the check does not depend
    # on whether (and which) nixfmt the host happens to have.
    nixfmt
    # The wasi-testsuite job's test runner (WebAssembly/wasi-testsuite
    # `test-runner/`, whose only requirement is colorama) and
    # `.github/wasi_testsuite_adapter.py`. From the pinned nixpkgs, so the
    # CI legs that have Nix take Python from here rather than from
    # actions/setup-python's tool cache, which a self-hosted runner lacks.
    (python3.withPackages (ps: [ ps.colorama ]))

    figlet
  ]
  ++ extraPackages
  ++ preCommit.enabledPackages;

  # `cargo <subcommand>` looks for `cargo-<subcommand>` in `$CARGO_HOME/bin`
  # BEFORE it searches PATH. On any machine with rustup — including the
  # self-hosted macOS runner — that directory holds rustup's proxies, so a
  # cargo subcommand runs rustup's toolchain instead of the one above, and
  # fails with "'cargo-<subcommand>' is not installed for the toolchain".
  #
  # The shell therefore gets its own CARGO_HOME with an empty `bin/`, so
  # subcommand lookup falls through to PATH. `registry/` and `git/` are
  # symlinks to the real CARGO_HOME, and so are its config and credentials
  # when present: the download cache is shared, and only the proxy directory
  # is left behind.
  shellHook = ''
    _wasm_real_cargo_home="''${CARGO_HOME:-$HOME/.cargo}"
    _wasm_cargo_home="''${XDG_CACHE_HOME:-$HOME/.cache}/codetracer-wasm-recorder/cargo-home"
    if [ "$_wasm_real_cargo_home" != "$_wasm_cargo_home" ]; then
      mkdir -p "$_wasm_cargo_home" \
        "$_wasm_real_cargo_home/registry" "$_wasm_real_cargo_home/git"
      # Re-pointed on every entry, so a changed CARGO_HOME is followed
      # rather than left sharing the previous one's cache. Only a link
      # is ever replaced; a real file placed here is left alone.
      for _wasm_entry in registry git config.toml credentials.toml; do
        if [ -e "$_wasm_real_cargo_home/$_wasm_entry" ] &&
          { [ -L "$_wasm_cargo_home/$_wasm_entry" ] ||
            [ ! -e "$_wasm_cargo_home/$_wasm_entry" ]; }; then
          ln -sfn "$_wasm_real_cargo_home/$_wasm_entry" "$_wasm_cargo_home/$_wasm_entry"
        fi
      done
      export CARGO_HOME="$_wasm_cargo_home"
    fi
    unset _wasm_real_cargo_home _wasm_cargo_home _wasm_entry

    export EM_CACHE=/tmp/emcc/
    ${lib.optionalString (runtimeLibraries != [ ]) ''
      export LD_LIBRARY_PATH="${lib.makeLibraryPath runtimeLibraries}''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"
    ''}

    figlet "Welcome to Codetracer WASM recorder!"

    # Detect sibling codetracer-trace-format repo and set up CGO environment
    # for the Rust FFI trace writer. If the sibling is not found, only the
    # pure-Go writer will be available (CGO_ENABLED stays at 0).
    source scripts/detect-trace-format.sh

    ${ownRepoOnly installGitHooks}
  '';
}
