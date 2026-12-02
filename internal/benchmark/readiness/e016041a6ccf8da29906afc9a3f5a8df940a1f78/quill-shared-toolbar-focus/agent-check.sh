#!/bin/bash
set -euo pipefail
command -v xauth >/dev/null || { echo "missing required command: xauth" >&2; exit 127; }
