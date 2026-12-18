#!/usr/bin/env bash
# Copy files out of one pinned Git commit without the GitHub contents API.
#
# The spec-test and libsodium recipes used to list a directory with
#   curl https://api.github.com/repos/<repo>/contents/<dir>?ref=<ref>
#   | jq -r '.[] | .download_url'
# That endpoint is on the anonymous REST quota (60 requests/hour/IP;
# https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api).
# When the quota is spent the body is an error object, not an array, and
# jq fails with "Cannot index string with string \"download_url\"" — or
# the rest of the pipeline writes nothing and the make target still
# exits 0. CI runners that share one egress IP hit this regularly.
#
# codeload.github.com serves the same commit as a tar.gz and that
# download is not counted against the contents-API quota
# (https://docs.github.com/en/repositories/working-with-files/using-files/downloading-source-code-archives):
#
#   https://codeload.github.com/<owner>/<repo>/tar.gz/<ref>
#
# The archive has a single top-level directory (<repo>-<ref>). This
# script copies files that sit directly in the requested subdirectory,
# the same set the contents API returns for that path: nested
# directories are not walked (the simd tests are a separate listing,
# and threads' simd/ and the simd meta/ directory were never downloaded).
# The name filter is an unanchored extended regex, the same match
# `grep -E` applied to those download URLs:
#
#   .wast         spec core and spec simd
#   atomic.wast   threads (only atomic.wast at that ref)
#   .             libsodium (every file in the directory)
#
# Usage:
#   fetch-pinned-github-dir.sh <owner/repo> <ref> <dest> <regex> <subdir> [subdir...]
#
# <dest> is created if needed and is relative to the caller's cwd.
# A subdirectory that does not exist, or that contains no matching
# file, is an error: an empty testdata directory is what the rate-limit
# failure used to leave behind, and it must not look like success.

set -euo pipefail

if [[ $# -lt 5 ]]; then
  echo "usage: fetch-pinned-github-dir.sh <owner/repo> <ref> <dest> <regex> <subdir> [subdir...]" >&2
  exit 2
fi

repo=$1
ref=$2
dest=$3
pattern=$4
shift 4

# owner and name are a single path segment each. The ref is too: the
# pinned values are a tag (wg-1.0) or a full commit sha, never a branch
# with a slash. Rejecting anything else keeps the codeload URL a URL
# and not a path we interpolate further.
valid_segment() {
  local s=$1
  [[ -n "$s" && "$s" != *..* ]] || return 1
  local rest=${s//[A-Za-z0-9._-]/}
  [[ -z "$rest" ]]
}
owner=${repo%%/*}
name=${repo#*/}
if [[ "$owner" == "$repo" || "$name" == */* ]] || ! valid_segment "$owner" || ! valid_segment "$name"; then
  echo "error: repository must be owner/name, got ${repo}" >&2
  exit 2
fi
if ! valid_segment "$ref"; then
  echo "error: refusing ref ${ref}" >&2
  exit 2
fi

url="https://codeload.github.com/${repo}/tar.gz/${ref}"

workdir=$(mktemp -d)
trap 'rm -rf "$workdir"' EXIT
archive="$workdir/src.tar.gz"
unpack="$workdir/unpack"
mkdir -p "$unpack" "$dest"

if ! curl -fsSL -o "$archive" "$url"; then
  echo "error: failed to download ${repo}@${ref} from ${url}" >&2
  exit 1
fi
if ! tar -xzf "$archive" -C "$unpack"; then
  echo "error: ${url} is not a gzipped tar archive of ${repo}@${ref}" >&2
  exit 1
fi

shopt -s nullglob
tops=("$unpack"/*/)
shopt -u nullglob
if [[ ${#tops[@]} -ne 1 ]]; then
  echo "error: ${url} has ${#tops[@]} top-level directories, expected 1" >&2
  exit 1
fi
root=${tops[0]%/}

for sub in "$@"; do
  dir="$root/$sub"
  if [[ ! -d "$dir" ]]; then
    echo "error: ${repo}@${ref} has no directory ${sub}" >&2
    exit 1
  fi
  find "$dir" -mindepth 1 -maxdepth 1 -type f >"$workdir/files"
  matched=0
  while IFS= read -r f; do
    [[ -n "$f" ]] || continue
    base=${f##*/}
    # Unanchored ERE, matching `grep -E`. The right-hand side is
    # unquoted on purpose so bash treats it as a regex.
    if [[ $base =~ $pattern ]]; then
      cp -f "$f" "$dest/$base"
      matched=$((matched + 1))
    fi
  done <"$workdir/files"
  if [[ $matched -eq 0 ]]; then
    echo "error: ${repo}@${ref}:${sub} has no files matching /${pattern}/" >&2
    exit 1
  fi
done
