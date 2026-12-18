#!/usr/bin/env bash
# The spec-test downloads (v1, v2, v2 simd, threads) and the libsodium
# benchmark target used to list a pinned directory through the anonymous
# GitHub contents API and pipe the body into `jq -r '.[] | .download_url'`.
# When that per-IP quota is spent, the body is an error object, not an
# array. jq then dies with
#   Cannot index string with string "download_url"
# and, because xargs is the last stage of the pipeline, the make target
# often exits 0 having written nothing.
#
# This runs each of those recipes with a curl shim first on PATH:
#   * any api.github.com URL is answered with that rate-limit object;
#   * an archive URL whose ref is one of the pinned refs is answered with
#     a local fixture archive (a few crafted files, not the upstream tree);
#   * any other URL is passed through to the real curl, unless
#     CURL_SHIM_OFFLINE=1, which this test sets so a recipe cannot fall
#     back to a real download.
# The pass-through branch is what a non-offline caller of the shim gets;
# the test itself stays on fixtures.
#
# A recipe passes when it materialises exactly the files the fixture says
# that pinned directory contains, or when it fails with a message that
# names the rate limit. Silently writing nothing is a failure either way.
#
# wast2json is stubbed. The assertion is about which files the download
# wrote; the text-format conversion that follows is not under test, and
# the real wabt tool is not required.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

COPY="$WORK/repo"
FIXTURES="$WORK/fixtures"
LOGS="$WORK/logs"
mkdir -p "$COPY" "$FIXTURES" "$LOGS" "$WORK/bin" "$WORK/trees"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

REAL_CURL="$(command -v curl)"
[[ -n "$REAL_CURL" ]] || fail "curl is not on PATH"

# The shim is the curl every recipe invokes. Paths come from the
# environment so the script below stays free of the temp directory's name.
cat >"$WORK/bin/curl" <<'SHIM'
#!/usr/bin/env bash
# Test double for curl. See tests/download-without-anon-api-test.sh.
set -euo pipefail

log() { printf '%s\n' "$*" >>"${CURL_SHIM_LOG:?}"; }

url=""
output=""
remote_name=0
args=("$@")
i=0
n=${#args[@]}
while [[ $i -lt $n ]]; do
  a=${args[$i]}
  if [[ "$a" == "--output" ]]; then
    i=$((i + 1))
    output=${args[$i]:-}
  elif [[ "$a" == --output=* ]]; then
    output=${a#--output=}
  elif [[ "$a" == "--url" ]]; then
    i=$((i + 1))
    url=${args[$i]:-}
  elif [[ "$a" == --url=* ]]; then
    url=${a#--url=}
  elif [[ "$a" == -* && "$a" != "-" ]]; then
    if [[ "$a" == --* ]]; then
      case "$a" in
        --retry | --retry-delay | --retry-max-time | --connect-timeout | --max-time | --header | --user-agent | --max-redirs | --write-out | --data | --data-raw | --data-binary | --user | --referer | --form | --form-string)
          i=$((i + 1))
          ;;
      esac
    else
      flags=${a#-}
      j=0
      while [[ $j -lt ${#flags} ]]; do
        c=${flags:$j:1}
        case "$c" in
          O) remote_name=1 ;;
          o)
            rest=${flags:$((j + 1))}
            if [[ -n "$rest" ]]; then
              output=$rest
            else
              i=$((i + 1))
              output=${args[$i]:-}
            fi
            break
            ;;
          d | H | A | m | w | u | e | F | X | b | c | E | K | P | Q | T | z)
            rest=${flags:$((j + 1))}
            if [[ -z "$rest" ]]; then
              i=$((i + 1))
            fi
            break
            ;;
        esac
        j=$((j + 1))
      done
    fi
  else
    url=$a
  fi
  i=$((i + 1))
done

emit() {
  # $1 is a file to copy, or empty to write the rate-limit object on stdin.
  local src=$1
  local dest=$output
  if [[ $remote_name -eq 1 && -z "$dest" && -n "$url" ]]; then
    local base=${url%%\?*}
    base=${base%/}
    dest=${base##*/}
  fi
  if [[ -z "$dest" || "$dest" == "-" ]]; then
    if [[ -n "$src" ]]; then cat "$src"; else cat; fi
  else
    if [[ -n "$src" ]]; then cp -f "$src" "$dest"; else cat >"$dest"; fi
  fi
}

if [[ -z "$url" ]]; then
  log "no-url"
  echo "curl shim: no URL in arguments: $*" >&2
  exit 2
fi

host=$url
host=${host#*://}
host=${host%%/*}
host=${host%%\?*}
host=${host#*@}
host=${host%%:*}

if [[ "$host" == "api.github.com" ]]; then
  log "rate-limit $url"
  # The anonymous contents API returns this object (HTTP 403) once the
  # per-IP quota is spent. curl without -f exits 0 and writes the body,
  # which is what the recipes do. `.[]` then yields the message string,
  # and indexing it with "download_url" is the jq error under test.
  emit "" <<'JSON'
{"message":"API rate limit exceeded for 0.0.0.0. (But here's the good news: Authenticated requests get a higher rate limit. Check out the documentation for more details.)","documentation_url":"https://docs.github.com/rest/overview/resources-in-the-rest-api#rate-limiting"}
JSON
  exit 0
fi

ref=${url%%\?*}
ref=${ref%/}
ref=${ref##*/}
ref=${ref%.tar.gz}
fixture="${CURL_SHIM_FIXTURES:?}/$ref.tar.gz"
if [[ -f "$fixture" ]]; then
  log "fixture $url"
  emit "$fixture"
  exit 0
fi

log "passthrough $url"
if [[ "${CURL_SHIM_OFFLINE:-}" == 1 ]]; then
  echo "curl shim: refusing network fetch of $url" >&2
  exit 6
fi
exec "${CURL_SHIM_REAL:?}" "$@"
SHIM
chmod +x "$WORK/bin/curl"

# The download is what this test scores. wast2json rewrites each .wast
# into json/wasm and is not part of that score; a missing wabt install
# must not look like a failed download.
cat >"$WORK/bin/wast2json" <<'STUB'
#!/bin/sh
exit 0
STUB
chmod +x "$WORK/bin/wast2json"

export CURL_SHIM_FIXTURES="$FIXTURES"
export CURL_SHIM_LOG="$WORK/curl-shim.log"
export CURL_SHIM_OFFLINE=1
export CURL_SHIM_REAL="$REAL_CURL"
export PATH="$WORK/bin:$PATH"
unset CDPATH MAKEFLAGS

# The shim really is first, and its api.github.com body really is the
# rate-limit object (an object, so `.[]` yields a string).
shim_body="$(curl -sS "https://api.github.com/repos/WebAssembly/spec/contents/test/core?ref=wg-1.0")"
case "$shim_body" in
  "{"*'"message"'*"rate limit"*) ;;
  *) fail "curl shim did not answer api.github.com with the rate-limit object: $shim_body" ;;
esac
case "$shim_body" in
  "["*) fail "curl shim answered api.github.com with a JSON array" ;;
esac
: >"$CURL_SHIM_LOG"

# Fixture archives use the codeload layout: one top-level directory, then
# the repo paths. Files outside the directory the old contents listing
# returned, and files nested under it, are present so a recursive extract
# or a wrong directory fails the comparison.
add_file() {
  local root=$1 rel=$2 content=$3
  mkdir -p "$WORK/trees/$root/$(dirname "$rel")"
  printf '%s\n' "$content" >"$WORK/trees/$root/$rel"
}

pack() {
  local ref=$1 root=$2
  tar -czf "$FIXTURES/$ref.tar.gz" -C "$WORK/trees" "$root"
}

# spec v1, ref wg-1.0. The contents listing is test/core, files whose
# names match `.wast`, one level deep.
add_file spec-wg-1.0 test/core/address.wast "v1 address"
add_file spec-wg-1.0 test/core/block.wast "v1 block"
add_file spec-wg-1.0 test/core/README.md "v1 readme"
add_file spec-wg-1.0 test/core/simd/nested.wast "v1 nested"
add_file spec-wg-1.0 test/other/address.wast "v1 other"
pack wg-1.0 spec-wg-1.0

# spec v2, one ref, two listings: test/core and test/core/simd.
add_file "spec-1c5e5d178bd75c79b7a12881c529098beaee2a05" test/core/i32.wast "v2 i32"
add_file "spec-1c5e5d178bd75c79b7a12881c529098beaee2a05" test/core/run.py "v2 run"
add_file "spec-1c5e5d178bd75c79b7a12881c529098beaee2a05" test/core/simd/simd_i32.wast "v2 simd"
add_file "spec-1c5e5d178bd75c79b7a12881c529098beaee2a05" test/core/simd/meta/deep.wast "v2 deep"
add_file "spec-1c5e5d178bd75c79b7a12881c529098beaee2a05" test/core/proposals/other.wast "v2 proposal"
pack 1c5e5d178bd75c79b7a12881c529098beaee2a05 "spec-1c5e5d178bd75c79b7a12881c529098beaee2a05"

# threads. The listing is test/core and the filter is atomic.wast, so a
# sibling .wast and a nested atomic.wast stay out.
add_file "threads-3635ca51a17e57e106988846c5b0e0cc48ac04fc" test/core/atomic.wast "threads atomic"
add_file "threads-3635ca51a17e57e106988846c5b0e0cc48ac04fc" test/core/address.wast "threads address"
add_file "threads-3635ca51a17e57e106988846c5b0e0cc48ac04fc" test/core/simd/atomic.wast "threads nested atomic"
pack 3635ca51a17e57e106988846c5b0e0cc48ac04fc "threads-3635ca51a17e57e106988846c5b0e0cc48ac04fc"

# libsodium. The listing is every file directly in 2022-12/wasm, including
# a non-wasm file and a dotfile. A nested wasm file is not in that listing.
add_file "webassembly-benchmarks-7e86d68e99e60130899fbe3b3ab6e9dce9187a7c" 2022-12/wasm/box.wasm "sodium box"
add_file "webassembly-benchmarks-7e86d68e99e60130899fbe3b3ab6e9dce9187a7c" 2022-12/wasm/auth.wasm "sodium auth"
add_file "webassembly-benchmarks-7e86d68e99e60130899fbe3b3ab6e9dce9187a7c" 2022-12/wasm/notes.txt "sodium notes"
add_file "webassembly-benchmarks-7e86d68e99e60130899fbe3b3ab6e9dce9187a7c" 2022-12/wasm/.gitkeep "sodium dot"
add_file "webassembly-benchmarks-7e86d68e99e60130899fbe3b3ab6e9dce9187a7c" 2022-12/wasm/extra/hidden.wasm "sodium hidden"
add_file "webassembly-benchmarks-7e86d68e99e60130899fbe3b3ab6e9dce9187a7c" 2022-12/wasm-old/box.wasm "sodium stale"
pack 7e86d68e99e60130899fbe3b3ab6e9dce9187a7c "webassembly-benchmarks-7e86d68e99e60130899fbe3b3ab6e9dce9187a7c"

# A copy of the makefile (and the fetcher, once it exists) so a recipe
# that deletes its testdata directory cannot touch the real tree.
cp "$REPO_ROOT/Makefile" "$COPY/Makefile"
if [[ -f "$REPO_ROOT/scripts/fetch-pinned-github-dir.sh" ]]; then
  mkdir -p "$COPY/scripts"
  cp "$REPO_ROOT/scripts/fetch-pinned-github-dir.sh" "$COPY/scripts/"
fi
# libsodium's recipe cds into this directory; the spectest recipes create
# their own. Create it so the rate-limit path is the curl pipeline, not a
# missing directory.
mkdir -p "$COPY/internal/integration_test/libsodium/testdata"

run_recipe() {
  local name=$1
  shift
  set +e
  make --no-print-directory -C "$COPY" "$@" >"$LOGS/$name.log" 2>&1
  local status=$?
  set -e
  printf '%s\n' "$status" >"$LOGS/$name.status"
}

# $1 recipe name, $2 destination directory relative to the copy.
# Remaining args are pairs: basename, expected content (a trailing
# newline is added, matching add_file).
expect_files() {
  local name=$1 dest_rel=$2
  shift 2
  local dest="$COPY/$dest_rel"
  local status
  status="$(cat "$LOGS/$name.status")"
  local log="$LOGS/$name.log"

  local tmp expected_list="$WORK/expected-$name"
  : >"$expected_list"
  local ok=1
  local base content
  while [[ $# -ge 2 ]]; do
    base=$1
    content=$2
    shift 2
    printf '%s\n' "$base" >>"$expected_list"
    if [[ ! -f "$dest/$base" ]]; then
      ok=0
      break
    fi
    tmp="$WORK/one-file"
    printf '%s\n' "$content" >"$tmp"
    if ! cmp -s "$tmp" "$dest/$base"; then
      ok=0
      break
    fi
  done

  if [[ $ok -eq 1 ]]; then
    local actual="$WORK/actual-$name"
    if [[ -d "$dest" ]]; then
      find "$dest" -mindepth 1 -maxdepth 1 -type f -exec basename {} \; | LC_ALL=C sort >"$actual"
    else
      : >"$actual"
    fi
    if ! LC_ALL=C sort "$expected_list" | cmp -s - "$actual"; then
      ok=0
    fi
  fi

  if [[ $ok -eq 1 && "$status" -eq 0 ]]; then
    echo "PASS: $name fetched the fixture files"
    return 0
  fi
  if [[ "$status" -ne 0 ]] && grep -Eiq 'rate limit' "$log"; then
    echo "PASS: $name failed and named the rate limit"
    return 0
  fi

  echo "FAIL: $name neither fetched the expected files nor failed naming the rate limit (exit $status)" >&2
  echo "--- make output ---" >&2
  cat "$log" >&2
  echo "--- files in $dest_rel ---" >&2
  if [[ -d "$dest" ]]; then
    find "$dest" -mindepth 1 -maxdepth 1 -type f -exec basename {} \; | LC_ALL=C sort >&2 || true
  else
    echo "(directory missing)" >&2
  fi
  return 1
}

failures=0
note_failure() { failures=$((failures + 1)); }

run_recipe build.spectest.v1 build.spectest.v1
expect_files build.spectest.v1 internal/integration_test/spectest/v1/testdata \
  address.wast "v1 address" \
  block.wast "v1 block" || note_failure

run_recipe build.spectest.v2 build.spectest.v2
expect_files build.spectest.v2 internal/integration_test/spectest/v2/testdata \
  i32.wast "v2 i32" \
  simd_i32.wast "v2 simd" || note_failure

run_recipe build.spectest.threads build.spectest.threads
expect_files build.spectest.threads internal/integration_test/spectest/threads/testdata \
  atomic.wast "threads atomic" || note_failure

run_recipe libsodium libsodium
expect_files libsodium internal/integration_test/libsodium/testdata \
  box.wasm "sodium box" \
  auth.wasm "sodium auth" \
  notes.txt "sodium notes" \
  .gitkeep "sodium dot" || note_failure

if [[ "$failures" -ne 0 ]]; then
  echo "$failures download recipe(s) still depend on the anonymous contents API" >&2
  echo "--- curl shim log ---" >&2
  cat "$CURL_SHIM_LOG" >&2
  exit 1
fi

# A passing run must have stayed on the shim. A passthrough line means a
# URL escaped to the real curl; offline mode turns that into a recipe
# failure above, and this catches a shim that logged one anyway.
if grep -q '^passthrough ' "$CURL_SHIM_LOG"; then
  echo "FAIL: a download escaped the fixture shim:" >&2
  grep '^passthrough ' "$CURL_SHIM_LOG" >&2
  exit 1
fi

echo "all four download recipes fetched their fixture files without the contents API"
