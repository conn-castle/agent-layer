#!/usr/bin/env bash
# Run by release.yml in agent-layer-web, with RELEASE_TAG set:
#   guard <base-sha>         Reject releases newer than RELEASE_TAG added since base-sha.
#   regenerate <state-file>  Rebuild and commit the website; write "ready" or "no-changes".
# Execute, never source: website build code can modify this file before the push
# step, whose shell holds the push credentials.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

git_no_token() {
  env -u WEB_PUSH_TOKEN git -c core.hooksPath=/dev/null "$@"
}

guard_no_newer_release_added() {
  env -u WEB_PUSH_TOKEN python3 - "${RELEASE_TAG}" "$1" <<'PY'
import json, pathlib, re, subprocess, sys
tag = sys.argv[1].lstrip("v")
target = tuple(int(x) for x in tag.split("."))
base_sha = sys.argv[2].strip()
vpath = pathlib.Path("versions.json")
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
        ["git", "-c", "core.hooksPath=/dev/null", "show", f"{base_sha}:versions.json"],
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
  env -u WEB_PUSH_TOKEN npm ci
  (
    cd "${repo_root}"
    env -u WEB_PUSH_TOKEN AL_NO_NETWORK=1 go run ./cmd/publish-site \
      --tag "${RELEASE_TAG}" --repo-b-dir "agent-layer-web"
  )
  env -u WEB_PUSH_TOKEN npm run build
  env -u WEB_PUSH_TOKEN python3 "${repo_root}/scripts/check-website-assets.py" build
  git_no_token add -A
  if git_no_token diff --cached --quiet; then
    echo "no-changes" > "$1"
  else
    git_no_token commit -m "Publish site for ${RELEASE_TAG}"
    echo "ready" > "$1"
  fi
}

case "$1" in
  guard) guard_no_newer_release_added "$2" ;;
  regenerate) regenerate_website "$2" ;;
  *) echo "ERROR: unknown command: $1" >&2; exit 2 ;;
esac
