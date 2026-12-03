## The compiler SDK ``repro.nim`` builds and tests this repository with.
##
## The three packages are views of ONE Nix store path
## (``tools/test-sdk/default.nix``): Go 1.24, fenix stable ``rustc`` with the
## ``wasm32-wasip1`` standard library, and a native C compiler wrapper whose
## flags carry the pinned zstd headers, library directory and rpath. The
## expression reads this repository's committed ``flake.lock``, the lock
## ``shell.nix`` takes the same compilers from, so the graph and the dev shell
## compile with one toolchain. Each lock identity hashes the expression
## together with ``flake.lock``, so moving a flake pin selects a new SDK.
##
## The Go test subprocesses run ``rustc`` (the wasm fixture builders in
## ``cmd/wazero``) and ``cc`` (cgo) by their executable names; an edge that
## names these packages gets the SDK's ``bin`` directory on its ``PATH``.
##
## The packages have no Windows realization: Windows has no Nix, and no
## supported Windows provisioning for this toolchain exists yet.
## ``repro.nim`` declares them only off Windows and gives the Windows graph
## explicit capability-unavailable edges instead.
##
## codetracer-wasm-instrumenter provisions the same SDK for the golden-fixture
## edge it runs in this repository, from the same expression body.
import blake3
import repro_project_dsl

const sdkSourceBytes = staticRead("tools/test-sdk/default.nix") & "\0" &
  staticRead("flake.lock")
let sdkSourceIdentity = blake3.toHex(blake3.digest(sdkSourceBytes))

package `recorder-go-sdk`:
  provisioning:
    nixPackage "codetracer-wasm-recorder-test-sdk", executablePath = "bin/go",
      expressionFile = "tools/test-sdk/default.nix",
      lockIdentity = "flake-lock:go1.24+fenix-stable-wasip1+native-zstd:" & sdkSourceIdentity

package `recorder-rustc-sdk`:
  provisioning:
    nixPackage "codetracer-wasm-recorder-test-sdk", executablePath = "bin/rustc",
      expressionFile = "tools/test-sdk/default.nix",
      lockIdentity = "flake-lock:fenix-stable-wasip1:" & sdkSourceIdentity

package `recorder-cc-sdk`:
  provisioning:
    nixPackage "codetracer-wasm-recorder-test-sdk", executablePath = "bin/cc",
      expressionFile = "tools/test-sdk/default.nix",
      lockIdentity = "flake-lock:native-cc+zstd:" & sdkSourceIdentity
