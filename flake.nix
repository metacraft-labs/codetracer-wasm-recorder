{
  description = "CodeTracer WASM Recorder — a fork of wazero with execution tracing";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-25.11";
    flake-parts.url = "github:hercules-ci/flake-parts";
    fenix = {
      url = "github:nix-community/fenix";
      inputs.nixpkgs.follows = "nixpkgs";
    };
    pre-commit-hooks.url = "github:cachix/git-hooks.nix";
    # The CTFS trace writer's C FFI (`packages.trace-writer-ffi`), which the
    # cgo writer in `tracewriter/ctfs_writer.go` links.
    codetracer-trace-format-nim.url = "github:metacraft-labs/codetracer-trace-format-nim/agents";
    # Older Go releases the upstream workflows test with, which the main
    # nixpkgs (25.11) no longer carries and 24.11 still does: wazero's floor
    # Go 1.22 (go.mod's `go 1.22.0`) for the `go-floor` dev shell, and Go 1.23,
    # the newest TinyGo 0.35 supports, for the `go-1-23` dev shell. Only those
    # two Go packages are taken from it.
    nixpkgs-go-floor.url = "github:NixOS/nixpkgs/nixos-24.11";
  };

  outputs =
    inputs@{ flake-parts, ... }:
    flake-parts.lib.mkFlake { inherit inputs; } {
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      perSystem =
        {
          pkgs,
          inputs',
          self',
          system,
          ...
        }:
        let
          # The flake check's `lint` hook carries its own tools. The check runs
          # in the Nix build sandbox, where nothing puts `just`, `go`, a C
          # compiler or `nixfmt` on PATH, so a bare `just lint` entry failed to
          # start at all ("Executable `just` not found"). `go vet` type-checks
          # the cgo writer (`tracewriter/ctfs_writer.go`), so cgo is on and
          # pointed at the packaged trace-writer FFI's headers, as
          # `wazero.nix` does for the build; vetting does not link. The
          # sandbox has no writable HOME, so the Go caches go to a temporary
          # directory. The installed git hook keeps running `just lint` from
          # the committed `.pre-commit-config.yaml` with the dev shell's tools.
          traceWriterFfi = inputs'.codetracer-trace-format-nim.packages.trace-writer-ffi;
          lintHook = pkgs.writeShellApplication {
            name = "wasm-recorder-lint";
            runtimeInputs = [
              pkgs.just
              pkgs.bash
              pkgs.coreutils
              pkgs.findutils
              pkgs.go_1_24
              pkgs.gcc
              pkgs.nixfmt
            ];
            text = ''
              scratch="$(mktemp -d)"
              trap 'rm -rf "$scratch"' EXIT
              export HOME="$scratch/home" GOCACHE="$scratch/go-cache" GOPATH="$scratch/go"
              export GOFLAGS=-mod=vendor GOTOOLCHAIN=local
              export CGO_ENABLED=1 CGO_CFLAGS="-I${traceWriterFfi}/include"
              exec just lint
            '';
          };
          preCommit = inputs.pre-commit-hooks.lib.${system}.run {
            src = ./.;
            hooks = {
              lint = {
                enable = true;
                name = "Lint";
                entry = pkgs.lib.getExe lintHook;
                language = "system";
                pass_filenames = false;
              };
            };
          };
          # The committed `.pre-commit-config.yaml` is what the pre-commit hook
          # runs, with the flake's pre-commit: the flake provides the tools, the
          # committed config provides the rules. git-hooks.nix's own installer
          # refuses to replace a committed config and then installs nothing.
          installGitHooks = ''
            bash ${./scripts/install-git-hooks.sh} ${pkgs.lib.getExe preCommit.config.package} || exit $?
          '';
          # The hooks are installed into
          # `git rev-parse --show-toplevel` of the directory the shell is entered
          # from, so `nix develop /path/to/this-repo` run inside another checkout
          # would plant this repository's hooks there. `ownRepoOnly` runs a snippet
          # only when that toplevel is this repository, recognised by a `flake.nix`
          # identical to the one this shell was evaluated from; anything it cannot
          # establish counts as another repository, so it fails safe.
          # tests/test_dev_shell_writes_nothing_elsewhere.sh
          ownRepoOnly = script: ''
            _own_repo_root="$(${pkgs.git}/bin/git rev-parse --show-toplevel 2>/dev/null || true)"
            if [ -n "$_own_repo_root" ] && [ -f "$_own_repo_root/flake.nix" ] \
              && [ "$(${pkgs.coreutils}/bin/sha256sum "$_own_repo_root/flake.nix" | ${pkgs.coreutils}/bin/cut -d' ' -f1)" \
                = "${builtins.hashFile "sha256" ./flake.nix}" ]; then
            ${script}
            # A clone where git-hooks.nix's own installer once ran keeps its RELATIVE
            # core.hooksPath `.git/hooks`, in the config every worktree shares. A linked
            # worktree cannot resolve it (there `.git` is a file), so git silently runs
            # no hooks there. Point it at the common hooks directory instead.
            if [ "$(${pkgs.git}/bin/git config --local --get core.hooksPath 2>/dev/null)" = .git/hooks ]; then
              ${pkgs.git}/bin/git config --local core.hooksPath "$(${pkgs.git}/bin/git rev-parse --path-format=absolute --git-common-dir)/hooks"
            fi
            # `pre-commit install` (and git-hooks.nix's installer, where it once ran)
            # moves each Reprobuild hook dispatcher aside to `<hook>.legacy` and puts
            # its shim in the slot, so the managed hook (for pre-push, the publication
            # gate) runs only by accident. Put the dispatcher back and chain the shim as
            # `<hook>.repro-local`, which the dispatcher runs: the layout
            # `repro hooks ensure --vcs` produces.
            _hooks="$(${pkgs.git}/bin/git rev-parse --path-format=absolute --git-path hooks 2>/dev/null || true)"
            for _legacy in "$_hooks"/*.legacy; do
              [ -f "$_legacy" ] && grep -q 'reprobuild hook dispatcher' "$_legacy" || continue
              _slot="''${_legacy%.legacy}"
              if [ -f "$_slot" ] && grep -q 'reprobuild hook dispatcher' "$_slot"; then
                rm -f "$_legacy"
              elif [ ! -e "$_slot" ] || grep -Eq '^# File generated by (pre-commit|prek)' "$_slot"; then
                if [ -f "$_slot.repro-local" ] && ! grep -Eq '^# File generated by (pre-commit|prek)' "$_slot.repro-local"; then
                  echo "git-hooks: $_slot.repro-local is your own hook; run 'repro hooks ensure --vcs' to reconcile." >&2
                  continue
                fi
                if [ -e "$_slot" ]; then mv -f "$_slot" "$_slot.repro-local"; fi
                mv -f "$_legacy" "$_slot"
              else
                echo "git-hooks: $_slot is not a pre-commit shim; run 'repro hooks ensure --vcs' to reconcile." >&2
              fi
            done
            unset _hooks _legacy _slot
            fi
            unset _own_repo_root
          '';
          shellArgs = {
            inherit
              pkgs
              self'
              inputs'
              preCommit
              ownRepoOnly
              installGitHooks
              ;
          };
        in
        {
          checks.pre-commit-check = preCommit;

          # The packaged binary records: a Stylus replay of the committed
          # fixture writes a `.ct` container.  This is the property a
          # consumer installing `packages.default` relies on, and the one a
          # build that silently fell back to the stub writer loses.
          checks.packaged-wazero-records = pkgs.runCommand "packaged-wazero-records" { } ''
            ${self'.packages.default}/bin/wazero run \
              --out-dir "$TMPDIR/trace" \
              --stylus=${./cmd/wazero/testdata/stylus/entrypoint_trace.json} \
              ${./cmd/wazero/testdata/stylus/entrypoint.wasm}
            if ! ls "$TMPDIR"/trace/*.ct >/dev/null 2>&1; then
              echo "the packaged wazero exited 0 but wrote no .ct container" >&2
              exit 1
            fi
            touch $out
          '';

          devShells.default = import ./shell.nix shellArgs;

          # The default shell with wazero's floor Go in place of the current
          # one: the upstream workflows test both (`go-version` matrices).
          devShells.go-floor = import ./shell.nix (
            shellArgs // { go = inputs'.nixpkgs-go-floor.legacyPackages.go_1_22; }
          );

          # The default shell with Go 1.23: the upstream TinyGo integration
          # jobs build and run their test binaries against its standard
          # library (TinyGo 0.35 supports Go up to 1.23).
          devShells.go-1-23 = import ./shell.nix (
            shellArgs // { go = inputs'.nixpkgs-go-floor.legacyPackages.go_1_23; }
          );

          # The default shell with a nightly Rust and cargo-fuzz, which
          # `make fuzz` (the upstream `fuzz` workflow job) runs: `cargo fuzz`
          # builds with nightly-only sanitizer-coverage flags. The nightly is
          # the one the pinned fenix input records.
          devShells.fuzz = import ./shell.nix (
            shellArgs
            // {
              rustToolchain = inputs'.fenix.packages.minimal.toolchain;
              extraPackages = [ pkgs.cargo-fuzz ];
              runtimeLibraries = [ pkgs.stdenv.cc.cc.lib ];
            }
          );

          # Default package: the recording-capable wazero, with the CTFS
          # writer linked from the trace-format FFI.
          packages.default = import ./wazero.nix {
            inherit pkgs;
            codetracer-trace-format-nim = traceWriterFfi;
          };
        };
    };
}
