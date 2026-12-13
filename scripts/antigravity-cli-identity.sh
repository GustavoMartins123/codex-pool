#!/usr/bin/env bash
# Reads the Antigravity CLI release the updater manifest publishes, verifies
# the archive against the manifest's SHA-512, and prints the version and the
# changelist stamped in the binary: the pair the pool advertises upstream.
#
#   scripts/antigravity-cli-identity.sh            print the pair
#   scripts/antigravity-cli-identity.sh --apply    also write it into the repository
#   scripts/antigravity-cli-identity.sh --commit   apply on a new branch and commit
#
# Options:
#   --manifest URL  updater manifest (default: the CLI's linux_amd64 manifest)
#   --root DIR      repository to update (default: this script's repository)
#
# The binary is never executed. See docs/antigravity-client-parity.md for the
# capture to run before moving the pinned pair.
set -euo pipefail

manifest_url="https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
apply=0
commit=0

usage() { sed -n '2,15p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }
fail() { printf 'antigravity-cli-identity: %s\n' "$*" >&2; exit 1; }

while [[ $# -gt 0 ]]; do
  case "$1" in
    --manifest) [[ $# -ge 2 ]] || fail "--manifest needs a URL"; manifest_url="$2"; shift 2 ;;
    --root) [[ $# -ge 2 ]] || fail "--root needs a directory"; root="$(cd "$2" && pwd)"; shift 2 ;;
    --apply) apply=1; shift ;;
    --commit) apply=1; commit=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done

for tool in curl tar grep sed python3; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is required"
done
if command -v sha512sum >/dev/null 2>&1; then
  sha512() { sha512sum "$1" | cut -d' ' -f1; }
elif command -v shasum >/dev/null 2>&1; then
  sha512() { shasum -a 512 "$1" | cut -d' ' -f1; }
else
  fail "sha512sum or shasum is required"
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

curl -fsSL "$manifest_url" -o "$work/manifest.json" || fail "cannot read the manifest at $manifest_url"
read -r version archive_url expected_sha < <(python3 - "$work/manifest.json" <<'PY'
import json, re, sys
manifest = json.load(open(sys.argv[1], encoding="utf-8"))
version = str(manifest.get("version", "")).strip()
url = str(manifest.get("url", "")).strip()
digest = str(manifest.get("sha512", "")).strip().lower()
if not re.fullmatch(r"[0-9]+(\.[0-9]+){1,3}([-+][0-9A-Za-z.-]+)?", version):
    sys.exit("manifest has no valid version")
if not url.startswith(("https://", "http://")):
    sys.exit("manifest has no archive URL")
if not re.fullmatch(r"[0-9a-f]{128}", digest):
    sys.exit("manifest has no SHA-512")
print(version, url, digest)
PY
) || fail "the manifest at $manifest_url is not usable"

curl -fsSL "$archive_url" -o "$work/cli.tar.gz" || fail "cannot download $archive_url"
actual_sha="$(sha512 "$work/cli.tar.gz")"
[[ "$actual_sha" == "$expected_sha" ]] || fail "SHA-512 mismatch for $archive_url"

mkdir "$work/cli"
tar -xzf "$work/cli.tar.gz" -C "$work/cli"
changelists="$(grep -raohE 'changelist [0-9]+ with baseline [0-9]+' "$work/cli" | sed -E 's/changelist ([0-9]+) .*/\1/' | sort -u)"
[[ -n "$changelists" ]] || fail "no changelist stamp found in the $version binary"
[[ "$(printf '%s\n' "$changelists" | wc -l)" -eq 1 ]] || fail "more than one changelist in the $version binary: $(echo $changelists)"
cl="$changelists"

printf 'version=%s\ncl=%s\n' "$version" "$cl"
[[ "$apply" -eq 1 ]] || exit 0

version_file="internal/antigravityversion/version.go"
ua_test_file="cmd/codex-pool/admin_antigravity_test.go"
[[ -f "$root/$version_file" && -f "$root/$ua_test_file" ]] || fail "$root is not a codex-pool checkout"
old_version="$(sed -nE 's/^[[:space:]]*FallbackClientVersion[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' "$root/$version_file")"
old_cl="$(sed -nE 's/^[[:space:]]*FallbackClientCL[[:space:]]*=[[:space:]]*"([^"]+)".*/\1/p' "$root/$version_file")"
[[ -n "$old_version" && -n "$old_cl" ]] || fail "cannot read the pinned pair from $version_file"
if [[ "$old_version" == "$version" && "$old_cl" == "$cl" ]]; then
  printf 'The repository already pins %s (cl %s).\n' "$version" "$cl"
  exit 0
fi

if [[ "$commit" -eq 1 ]]; then
  git -C "$root" diff --quiet -- "$version_file" "$ua_test_file" && git -C "$root" diff --cached --quiet \
    || fail "commit or stash local changes to $version_file, $ua_test_file and the index first"
  branch="chore/antigravity-cli-$version"
  git -C "$root" switch -q -c "$branch" || fail "cannot create branch $branch"
fi

sed -i.bak -E \
  -e "s/^([[:space:]]*FallbackClientVersion[[:space:]]*=[[:space:]]*)\"[^\"]+\"/\1\"$version\"/" \
  -e "s/^([[:space:]]*FallbackClientCL[[:space:]]*=[[:space:]]*)\"[^\"]+\"/\1\"$cl\"/" \
  "$root/$version_file"
old_ua="antigravity\/cli\/${old_version//./\\.} \(aidev_client; os_type=linux; arch=amd64; cl=$old_cl;"
new_ua="antigravity\/cli\/$version (aidev_client; os_type=linux; arch=amd64; cl=$cl;"
sed -i.bak -E "s/$old_ua/$new_ua/g" "$root/$ua_test_file"
rm -f "$root/$version_file.bak" "$root/$ua_test_file.bak"
printf 'Pinned %s (cl %s), was %s (cl %s).\n' "$version" "$cl" "$old_version" "$old_cl"

if [[ "$commit" -eq 1 ]]; then
  git -C "$root" add -- "$version_file" "$ua_test_file"
  git -C "$root" commit -q -m "Pin Antigravity CLI identity to $version (cl $cl)"
  printf 'Committed on %s. Capture the new CLI before opening a pull request (docs/antigravity-client-parity.md).\n' "$branch"
else
  printf 'Run go test ./... and capture the new CLI before committing (docs/antigravity-client-parity.md).\n'
fi
