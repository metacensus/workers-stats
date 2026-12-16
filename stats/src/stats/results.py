"""`results.json`: the library's name, the rows not pooled, and every value the run recorded.

`values` is `metacensus.v1.AnalysisReceipt.values`: `{"ref": "<step>/<name>", "value": "<decimal>"}`,
or `"<step>/<name>/<paperId>"` for one study's, which findings cite. `notPooled` holds each
row a `not_poolable` step marked, with its paper and the reason as
`AnalysisNotPoolable.Reason` names it. `library` is `AnalysisReceipt.library`.

The same plan and inputs give the same bytes: lists sorted, keys sorted, each value
printed in plain decimal notation to `SIGNIFICANT_DIGITS` significant digits, and
nothing about the time, host or paths.
"""

import json
import math
from decimal import Decimal
from importlib import metadata

SIGNIFICANT_DIGITS = 12


def library() -> str:
    return f"stats-{metadata.version('stats')}"


def decimal(value: float | int) -> str:
    """`value` in plain decimal notation, rounded to `SIGNIFICANT_DIGITS` significant digits."""
    if isinstance(value, int):
        return str(value)
    if not math.isfinite(value):
        raise ValueError(f"cannot record {value}")
    text = format(Decimal(f"{value:.{SIGNIFICANT_DIGITS}g}").normalize(), "f")
    return "0" if text == "-0" else text


def encode(values: dict[str, str], not_pooled: list[dict[str, str]]) -> bytes:
    document = {
        "library": library(),
        "notPooled": sorted(not_pooled, key=lambda r: (r["step"], r["rowId"])),
        "values": [{"ref": ref, "value": values[ref]} for ref in sorted(values)],
    }
    return (json.dumps(document, sort_keys=True, indent=2, ensure_ascii=True) + "\n").encode()
