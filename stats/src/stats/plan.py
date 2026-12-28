"""The plan: a JSON list of `metacensus.v1.AnalysisStep` in protojson form, decoded strictly.

Each step is `{"step": key, "call": name, "params": [{"name": n, "value": v}, …], "why": text}`.
`CALLS` is the library's calls and the parameters each takes, in order; a value is a
string the parameter parses.
"""

import codecs
import json
import re
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from typing import Literal, TypedDict

STEP = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]*")
PAPER = re.compile(r"[^/\s]+")
INPUT_FILE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]*\.csv")
PLOT_FILE = re.compile(r"[A-Za-z0-9][A-Za-z0-9_-]*\.svg")


class PlanError(ValueError):
    """The plan is refused."""


@dataclass(frozen=True)
class Param:
    """A parameter: its name, its parser, and its default: None when it is required, "" when it may be unset.

    `refers` names the call a parameter's value must be an earlier step of; `unset_reads` is
    what its brace reads when a step leaves it unset, for a parameter whose default is "".
    """

    name: str
    parse: Callable[[str], object]
    default: str | None = None
    refers: str = ""
    unset_reads: str = ""


def choice(reads: dict[str, str]) -> Callable[[str], str]:
    """A parser taking the keys of `reads`, each value's words as its brace reads it."""

    def parse(value: str) -> str:
        if value not in reads:
            raise ValueError(f"want one of {', '.join(reads)}")
        return value

    parse.reads = reads  # type: ignore[attr-defined]
    return parse


def pattern(regex: re.Pattern[str]) -> Callable[[str], str]:
    def parse(value: str) -> str:
        if not regex.fullmatch(value):
            raise ValueError(f"want a value of the form {regex.pattern}")
        return value

    parse.regex = regex  # type: ignore[attr-defined]
    return parse


def step_of(call: str) -> Param:
    return Param(call, pattern(STEP), refers=call)


# AnalysisNotPoolable.Reason's values, as a parameter spells them.
REASONS = {
    "fewer_than_two_studies": "FewerThanTwoStudies",
    "mixed_adjustment": "MixedAdjustment",
    "overlap_unresolved": "OverlapUnresolved",
    "unmapped_variants": "UnmappedVariants",
    "declined": "Declined",
}

# Each reason in words, from AnalysisNotPoolable.Reason's definitions.
REASON_READS = {
    "fewer_than_two_studies": "because fewer than two studies remain",
    "mixed_adjustment": "because adjusted and unadjusted ratios are among the studies",
    "overlap_unresolved": "because both papers of an overlap remain",
    "unmapped_variants": "because a study's variant spelling is in no variant",
    "declined": "because the agent declined to pool them",
}

CALLS: dict[str, tuple[Param, ...]] = {
    "effect_sizes": (
        Param("input", pattern(INPUT_FILE)),
        Param("measure", choice({"odds_ratio": "odds ratio", "risk_ratio": "risk ratio"})),
    ),
    "not_poolable": (
        step_of("effect_sizes"),
        Param("reason", choice(REASON_READS)),
        Param("row", str, default="", unset_reads="every row"),
    ),
    # `tau_squared` is random_effects' estimator.
    "pool": (
        step_of("effect_sizes"),
        Param(
            "method",
            choice(
                {
                    "fixed_effect": "taking every study to estimate one true effect",
                    "random_effects": "letting each study have its own true effect, the spread between studies estimated by {tau_squared}",
                }
            ),
            default="random_effects",
        ),
        Param(
            "tau_squared",
            choice({"reml": "restricted maximum likelihood", "dersimonian_laird": "DerSimonian and Laird's method of moments"}),
            default="reml",
        ),
    ),
    "heterogeneity": (step_of("pool"),),
    "forest_plot": (
        step_of("pool"),
        Param("file", pattern(PLOT_FILE)),
    ),
}


# What each call does, in one sentence, its braces as `AnalysisCall.reads` reads them.
READS: dict[str, str] = {
    "effect_sizes": "Compute each study's {measure} from the arm counts in {input}",
    "not_poolable": "Set {row} of {effect_sizes} aside as not poolable, {reason}",
    "pool": "Pool the studies of {effect_sizes} into one estimate, {method}",
    "heterogeneity": "Measure how far the studies {pool} pooled differ beyond chance",
    "forest_plot": "Draw the forest plot of {pool} as {file}",
}


class _ParamRequired(TypedDict):
    name: str


class ChoiceEntry(TypedDict):
    value: str
    reads: str


class ParamEntry(_ParamRequired, total=False):
    required: Literal[True]
    defaultValue: str
    pattern: str
    refers: str
    choices: list[ChoiceEntry]
    unsetReads: str


class CallEntry(TypedDict):
    call: str
    reads: str
    params: list[ParamEntry]


class CallList(TypedDict):
    items: list[CallEntry]


def registry() -> CallList:
    """CALLS and READS as `stats-run --calls` prints them: the protojson form of the list of calls the API serves."""
    items: list[CallEntry] = []
    for call, params in CALLS.items():
        entries: list[ParamEntry] = []
        for p in params:
            entry: ParamEntry = {"name": p.name}
            if p.default is None:
                entry["required"] = True
            elif p.default:
                entry["defaultValue"] = p.default
            if p.refers:
                entry["refers"] = p.refers
            elif hasattr(p.parse, "reads"):
                entry["choices"] = [{"value": v, "reads": r} for v, r in p.parse.reads.items()]
            elif hasattr(p.parse, "regex"):
                entry["pattern"] = p.parse.regex.pattern
            if p.unset_reads:
                entry["unsetReads"] = p.unset_reads
            entries.append(entry)
        items.append({"call": call, "reads": READS[call], "params": entries})
    return {"items": items}


@dataclass(frozen=True)
class Step:
    step: str
    call: str
    params: dict[str, str]
    why: str


def load(path: Path) -> list[Step]:
    data = path.read_bytes()
    try:
        value = json.loads(data.decode("utf-8-sig"), object_pairs_hook=_unique)
    except UnicodeDecodeError as e:
        offset = e.start + (len(codecs.BOM_UTF8) if data.startswith(codecs.BOM_UTF8) else 0)
        raise PlanError(f"plan {path.name} is not UTF-8: {e.reason} at byte {offset}") from e
    except json.JSONDecodeError as e:
        raise PlanError(f"plan {path.name} is not JSON: {e}") from e
    return parse(value)


def parse(value: object) -> list[Step]:
    if not isinstance(value, list) or not value:
        raise PlanError("plan: want a non-empty list of steps")
    steps: list[Step] = []
    calls: dict[str, str] = {}
    pooled: set[str] = set()
    plots: set[str] = set()
    # marked[source][row]: the not_poolable step marking it; row "" is every row.
    marked: dict[str, dict[str, str]] = {}
    for i, raw in enumerate(value):
        step = _step(raw, f"plan[{i}]", calls)
        where = f"step {step.step!r}"
        p = step.params
        match step.call:
            case "not_poolable":
                source, row = p["effect_sizes"], p["row"]
                if source in pooled:
                    raise PlanError(f"{where}: comes after a pool over {source!r}")
                rows = marked.setdefault(source, {})
                if row:
                    by = rows.get("") or rows.get(row)
                else:
                    by = next(iter(rows.values()), None)
                if by:
                    raise PlanError(f"{where}: marks a row of {source!r} that {by!r} marks")
                rows[row] = step.step
            case "pool":
                if by := marked.get(p["effect_sizes"], {}).get(""):
                    raise PlanError(f"{where}: pools {p['effect_sizes']!r}, every row of which {by!r} marks")
                pooled.add(p["effect_sizes"])
            case "forest_plot":
                if p["file"] in plots:
                    raise PlanError(f"{where}: file {p['file']!r} is written by an earlier step")
                plots.add(p["file"])
        calls[step.step] = step.call
        steps.append(step)
    return steps


def _step(raw: object, where: str, calls: dict[str, str]) -> Step:
    fields = _object(raw, where, {"step", "call", "params", "why"})
    key = _string(fields.get("step"), f"{where}.step")
    if not STEP.fullmatch(key):
        raise PlanError(f"{where}.step: {key!r} is not a key of the form {STEP.pattern}")
    if key in calls:
        raise PlanError(f"{where}.step: {key!r} repeats an earlier step's key")
    where = f"step {key!r}"
    call = _string(fields.get("call"), f"{where}.call")
    if call not in CALLS:
        raise PlanError(f"{where}: unknown call {call!r}")
    why = fields.get("why", "")
    if not isinstance(why, str):
        raise PlanError(f"{where}.why: want a string")
    given = fields.get("params", [])
    if not isinstance(given, list):
        raise PlanError(f"{where}.params: want a list")
    values: dict[str, str] = {}
    for j, param in enumerate(given):
        f = _object(param, f"{where}.params[{j}]", {"name", "value"})
        name = _string(f.get("name"), f"{where}.params[{j}].name")
        value = f.get("value", "")
        if not isinstance(value, str):
            raise PlanError(f"{where}: param {name!r}: want a string, got {json.dumps(value)}")
        if name in values:
            raise PlanError(f"{where}: param {name!r} repeats")
        values[name] = value
    order = [p.name for p in CALLS[call]]
    for name in values:
        if name not in order:
            raise PlanError(f"{where}: unknown param {name!r} for {call}")
    if sorted(values, key=order.index) != list(values):
        raise PlanError(f"{where}: params out of order; {call} takes {', '.join(order)}")
    if call == "pool" and values.get("method") == "fixed_effect" and "tau_squared" in values:
        raise PlanError(f"{where}: param 'tau_squared' is for random_effects alone")
    params: dict[str, str] = {}
    for p in CALLS[call]:
        value = values.get(p.name, p.default)
        if value is None:
            raise PlanError(f"{where}: missing param {p.name!r} for {call}")
        if value == p.default == "":
            params[p.name] = value
            continue
        try:
            p.parse(value)
        except ValueError as e:
            raise PlanError(f"{where}: param {p.name!r}: {value!r}: {e}") from None
        if p.refers and calls.get(value) != p.refers:
            raise PlanError(f"{where}: param {p.name!r}: {value!r} is no earlier {p.refers} step")
        params[p.name] = value
    return Step(key, call, params, why)


def _object(value: object, where: str, known: set[str]) -> dict:
    if not isinstance(value, dict):
        raise PlanError(f"{where}: want an object, got {json.dumps(value)}")
    for key in value:
        if key not in known:
            raise PlanError(f"{where}: unknown field {key!r}")
    return value


def _string(value: object, where: str) -> str:
    if not isinstance(value, str) or not value:
        raise PlanError(f"{where}: want a non-empty string, got {json.dumps(value)}")
    return value


def _unique(pairs: list[tuple[str, object]]) -> dict:
    """An object's keys, refused when one repeats, as protojson refuses them."""
    value: dict = {}
    for key, v in pairs:
        if key in value:
            raise PlanError(f"plan: key {key!r} repeats in an object")
        value[key] = v
    return value
