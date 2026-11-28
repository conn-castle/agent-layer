#!/usr/bin/env python3
"""Export the root-owned benchmark dispatch policy and exec al-real."""

from __future__ import annotations

import json
import os
import sys
from pathlib import Path

REAL_AL = "/usr/local/bin/al-real"
CONSTRAINTS = Path("/etc/agent-layer-benchmark-dispatch.json")


def _fail(message: str) -> None:
    """Exit with a benchmark dispatch constraint error."""
    print(f"benchmark dispatch constraint: {message}", file=sys.stderr)
    raise SystemExit(2)


def main() -> None:
    """Load root-owned dispatch targets, export AL_BENCHMARK_DISPATCH_TARGETS, and exec al-real."""
    try:
        constraints = json.loads(CONSTRAINTS.read_text(encoding="utf-8"))
        targets = constraints["targets"]
        if not isinstance(targets, list) or not targets:
            raise ValueError("targets must be a non-empty list")
        for target in targets:
            if not isinstance(target, dict) or not all(
                isinstance(target.get(key), str) and target[key].strip()
                for key in ("agent", "model", "reasoning_effort")
            ):
                raise ValueError("every target must be complete")
    except (OSError, KeyError, TypeError, ValueError, json.JSONDecodeError) as error:
        _fail(f"cannot load constraints: {error}")

    os.environ["AL_BENCHMARK_DISPATCH_TARGETS"] = json.dumps(targets, sort_keys=True)
    # Keep benchmark dispatches on the bundled container binary regardless of
    # any .agent-layer/al.version pin inside the evaluated task repository.
    os.environ["AL_DEV_BYPASS_VERSION_DISPATCH"] = "1"
    os.environ.pop("AL_DEV_SOURCE_ROOT", None)
    # Strip any custom-runner process tracking token so dispatched workers stay
    # governed solely by `al dispatch cancel`.
    os.environ.pop("AL_BENCHMARK_RUNNER_TOKEN", None)
    os.execv(REAL_AL, [REAL_AL, *sys.argv[1:]])


if __name__ == "__main__":
    main()
