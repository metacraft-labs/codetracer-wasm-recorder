{
  pkgs,
  codetracer-trace-format-nim ? null,
  # The source tree. The flake builds this checkout; the OS-package
  # derivation (packaging/nix/default.nix) passes a release checkout.
  src ? ./.,
  # Package identity and installed binary name. The defaults are the flake's
  # `packages.default`: the upstream `wazero` name, which codetracer's
  # launcher still looks the binary up by. The OS-package derivation installs
  # the recorder under its packaged name, `codetracer-wasm-recorder`
  # (packaging/recorder-metadata.yml `binary-name`), and versions it.
  pname ? "wazero",
  version ? null,
  binaryName ? "wazero",
  meta ? { },
  ...
}:
# wazero CodeTracer fork — CTFS-only Go binary.
#
# The recording path lives in `tracewriter/ctfs_writer.go` and links against
# the Nim C FFI from `codetracer-trace-format-nim`
# (`libcodetracer_trace_writer.a` + `include/codetracer_trace_writer.h`).
# `codetracer-trace-format-nim` is that FFI as built by its flake's
# `packages.trace-writer-ffi` (`lib/libcodetracer_trace_writer.a`,
# `include/*.h`).  Without it the binary still runs modules, but the CTFS
# writer's stub (`tracewriter/ctfs_writer_stub.go`) refuses to write a trace
# and every `--out-dir` run exits non-zero.
pkgs.buildGoModule (
  {
    inherit pname src;

    doCheck = false;

    subPackages = [ "cmd/wazero" ];

    vendorHash = null;

    # cgo is required to link against the Nim FFI; the non-cgo build is only
    # useful for sandboxed `go vet` runs and falls back to the stub writer.
    env.CGO_ENABLED = if codetracer-trace-format-nim != null then "1" else "0";

    buildInputs = pkgs.lib.optionals (codetracer-trace-format-nim != null) [
      codetracer-trace-format-nim
      pkgs.zstd
    ];

    # Point cgo at the FFI's include and lib directories.  The package ships
    # only the static archive, so the writer is linked into the binary.
    preBuild = pkgs.lib.optionalString (codetracer-trace-format-nim != null) ''
      export CGO_CFLAGS="-I${codetracer-trace-format-nim}/include"
      export CGO_LDFLAGS="-L${codetracer-trace-format-nim}/lib -L${pkgs.zstd.out}/lib -Wl,-rpath,${pkgs.zstd.out}/lib"
    '';
  }
  # Without a version the derivation is named by `pname` alone, as the
  # flake's package always was.
  // (if version == null then { name = pname; } else { inherit version; })
  // pkgs.lib.optionalAttrs (meta != { }) { inherit meta; }
  # `subPackages = [ "cmd/wazero" ]` installs `$out/bin/wazero`, named after
  # the package directory.
  // pkgs.lib.optionalAttrs (binaryName != "wazero") {
    postInstall = ''
      mv "$out/bin/wazero" "$out/bin/${binaryName}"
    '';
  }
)
