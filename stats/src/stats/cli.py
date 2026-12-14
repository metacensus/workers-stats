"""`stats-run <plan.json> <inputs-dir> <out-dir>`: exit 0 on success, 1 when the run is refused or fails, 2 on usage."""

import sys
from pathlib import Path

from stats.plan import PlanError
from stats.run import RunError, run

USAGE = "usage: stats-run <plan.json> <inputs-dir> <out-dir>"


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 3:
        print(USAGE, file=sys.stderr)
        return 2
    plan_path, inputs_dir, out_dir = (Path(a) for a in args)
    try:
        run(plan_path, inputs_dir, out_dir)
    except (PlanError, RunError) as e:
        print(f"stats-run: {e}", file=sys.stderr)
        return 1
    except OSError as e:
        print(f"stats-run: {e.filename}: {e.strerror}", file=sys.stderr)
        return 1
    return 0
