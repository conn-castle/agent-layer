#!/usr/bin/env bash
# Guard and regenerate the agent-layer-web checkout for release.yml's publish job.
#
# Usage (RELEASE_TAG must be set; agent-layer-web must be checked out at the
# repository root):
#   scripts/publish-website-update.sh guard <base-sha>
#   scripts/publish-website-update.sh regenerate <base-sha> <state-file>
#
# guard fails when agent-layer-web gained a release newer than RELEASE_TAG since
# <base-sha>; an empty <base-sha> counts every newer release as gained.
# regenerate runs the guard, rebuilds, validates, and commits the website, then
# writes "ready" (commit created) or "no-changes" to <state-file>.
#
# Website dependencies and build scripts are repository-controlled code, so every
# command runs without WEB_PUSH_TOKEN and git runs without repository hooks.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
web_dir="${repo_root}/agent-layer-web"

usage() {
  echo "Usage: $0 guard <base-sha> | regenerate <base-sha> <state-file>" >&2
  exit 2
}

git_no_token() {
  env -u WEB_PUSH_TOKEN git -c core.hooksPath=/dev/null "$@"
}

guard_no_newer_release_added() {
  env -u WEB_PUSH_TOKEN python3 - "${RELEASE_TAG}" "${web_dir}" "${base_sha}" <<'PY'
import json, pathlib, re, subprocess, sys
tag = sys.argv[1].lstrip("v")
target = tuple(int(x) for x in tag.split("."))
web_dir = pathlib.Path(sys.argv[2])
base_sha = sys.argv[3].strip()
vpath = web_dir / "versions.json"
if not vpath.exists():
    sys.exit(0)
def parse_newer(raw_json):
    out = set()
    for item in json.loads(raw_json):
        m = re.fullmatch(r"v?(\d+)\.(\d+)\.(\d+)", str(item))
        if m and tuple(int(g) for g in m.groups()) > target:
            out.add(str(item))
    return out
current_newer = parse_newer(vpath.read_text())
base_newer = set()
if base_sha:
    proc = subprocess.run(
        ["git", "-c", "core.hooksPath=/dev/null", "-C", str(web_dir), "show", f"{base_sha}:versions.json"],
        capture_output=True, text=True
    )
    if proc.returncode == 0 and proc.stdout.strip():
        base_newer = parse_newer(proc.stdout)
added_newer = sorted(current_newer - base_newer)
if added_newer:
    print(f"::error::agent-layer-web gained newer release(s) {added_newer} after build-website; refusing to overwrite with older release v{tag}.", file=sys.stderr)
    sys.exit(1)
PY
}

regenerate_website() {
  echo "Regenerating and validating website update against current agent-layer-web/main..."
  guard_no_newer_release_added
  cd "${web_dir}"
  env -u WEB_PUSH_TOKEN npm ci
  cd "${repo_root}"
  env -u WEB_PUSH_TOKEN AL_NO_NETWORK=1 go run ./cmd/publish-site \
    --tag "${RELEASE_TAG}" \
    --repo-b-dir "agent-layer-web"
  cd "${web_dir}"
  env -u WEB_PUSH_TOKEN npm run build
  env -u WEB_PUSH_TOKEN python3 "${repo_root}/scripts/check-website-assets.py" "${web_dir}/build"
  git_no_token add -A
  if git_no_token diff --cached --quiet; then
    echo "no-changes" > "${state_file}"
  else
    git_no_token commit -m "Publish site for ${RELEASE_TAG}"
    echo "ready" > "${state_file}"
  fi
}

: "${RELEASE_TAG:?RELEASE_TAG is required}"
case "${1:-}" in
  guard)
    [[ $# -eq 2 ]] || usage
    base_sha="$2"
    guard_no_newer_release_added
    ;;
  regenerate)
    [[ $# -eq 3 && -n "$3" ]] || usage
    base_sha="$2"
    state_file="$3"
    regenerate_website
    ;;
  *) usage ;;
esac
