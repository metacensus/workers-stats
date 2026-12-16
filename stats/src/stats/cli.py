"""`stats-run`: exits 0 on success, 1 when the run or plan is refused or fails, 2 on usage.

`--calls` prints the calls a plan may make and their parameters; `--check` parses a plan alone.
"""

import json
import sys
from pathlib import Path

from stats.plan import PlanError, load, registry
from stats.run import RunError, run

USAGE = "usage: stats-run <plan.json> <inputs-dir> <out-dir> | stats-run --check <plan.json> | stats-run --calls"


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    try:
        match args:
            case ["--calls"]:
                print(json.dumps(registry(), indent=2))
            case ["--check", plan_path]:
                load(Path(plan_path))
            case [plan_path, inputs_dir, out_dir] if not plan_path.startswith("--"):
                run(Path(plan_path), Path(inputs_dir), Path(out_dir))
            case _:
                print(USAGE, file=sys.stderr)
                return 2
    except (PlanError, RunError) as e:
        print(f"stats-run: {e}", file=sys.stderr)
        return 1
    except OSError as e:
        print(f"stats-run: {e.filename}: {e.strerror}", file=sys.stderr)
        return 1
    return 0
