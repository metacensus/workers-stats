"""A run: a plan's steps over its inputs, written as `results.json` and the plan's plots.

An input is a CSV with the columns `COLUMNS`: one row per study, keyed by its row id,
which a plan's `row` names, and by its paper id, which a study's values are recorded
under, with each arm's events and total.

The run writes only into the output directory, which it creates or which must be empty,
and only once every output is within `MAX_FILE_BYTES`; one over it fails the run, naming it.
"""

import codecs
import csv
import io
import math
import re
from collections.abc import Iterator
from dataclasses import dataclass
from pathlib import Path

from stats import effects, forest, plan, pooling, results

MAX_FILE_BYTES = 1 << 20
RESULTS_FILE = "results.json"
COLUMNS = ("row_id", "paper_id", "treatment_events", "treatment_total", "control_events", "control_total")

_MEASURES = {
    "odds_ratio": (effects.log_odds_ratio, "Odds ratio"),
    "risk_ratio": (effects.log_risk_ratio, "Risk ratio"),
}
# By method, and a random-effects pool's by its estimator.
_METHODS = {
    "fixed_effect": (pooling.fixed_effect, "Fixed effect"),
    "reml": (pooling.reml, "Random effects (REML)"),
    "dersimonian_laird": (pooling.dersimonian_laird, "Random effects (DerSimonian-Laird)"),
}


class RunError(ValueError):
    """The run fails on its inputs or its outputs."""


@dataclass(frozen=True)
class _Row:
    paper_id: str
    effect: effects.Effect
    repaired: bool


@dataclass(frozen=True)
class _Pool:
    measure: str
    rows: dict[str, _Row]
    weights: dict[str, float]
    pooled: pooling.Pooled
    label: str


class _Run:
    def __init__(self, inputs_dir: Path) -> None:
        self.inputs_dir = inputs_dir
        self.values: dict[str, str] = {}
        self.not_pooled: list[dict[str, str]] = []
        self.plots: dict[str, bytes] = {}
        self.tables: dict[str, tuple[str, dict[str, _Row]]] = {}
        self.marked: dict[str, dict[str, str]] = {}
        self.pools: dict[str, _Pool] = {}

    def record(self, step: str, name: str, value: float | int, paper: str = "") -> None:
        self.values[f"{step}/{name}/{paper}" if paper else f"{step}/{name}"] = results.decimal(value)

    def effect_sizes(self, s: plan.Step) -> None:
        measure = s.params["measure"]
        compute, _ = _MEASURES[measure]
        rows = {}
        for row_id, paper_id, table in _read(self.inputs_dir, s.params["input"]):
            try:
                effect = compute(table)
            except ValueError as e:
                raise RunError(f"step {s.step!r}: row {row_id!r}: {e}") from e
            rows[row_id] = _Row(paper_id, effect, table.has_zero())
            half = pooling.Z * math.sqrt(effect.variance)
            self.record(s.step, "estimate", math.exp(effect.effect), paper_id)
            self.record(s.step, "ci95_lower", math.exp(effect.effect - half), paper_id)
            self.record(s.step, "ci95_upper", math.exp(effect.effect + half), paper_id)
            self.record(s.step, "log_estimate", effect.effect, paper_id)
            self.record(s.step, "log_variance", effect.variance, paper_id)
        self.record(s.step, "rows", len(rows))
        self.record(s.step, "zero_cells_repaired", sum(r.repaired for r in rows.values()))
        self.tables[s.step] = (measure, rows)

    def not_poolable(self, s: plan.Step) -> None:
        source = s.params["effect_sizes"]
        _, rows = self.tables[source]
        row = s.params["row"]
        if row and row not in rows:
            raise RunError(f"step {s.step!r}: row {row!r} is not in {source!r}")
        marked = self.marked.setdefault(source, {})
        for row_id in [row] if row else list(rows):
            if row_id in marked:
                raise RunError(f"step {s.step!r}: row {row_id!r} is already marked by {marked[row_id]!r}")
            marked[row_id] = s.step
            self.not_pooled.append(
                {"step": s.step, "rowId": row_id, "paperId": rows[row_id].paper_id, "reason": plan.REASONS[s.params["reason"]]}
            )
        self.record(s.step, "rows", 1 if row else len(rows))

    def pool(self, s: plan.Step) -> None:
        source = s.params["effect_sizes"]
        measure, rows = self.tables[source]
        marked = self.marked.get(source, {})
        included = [r for r in rows if r not in marked]
        method = s.params["method"]
        pool_fn, label = _METHODS[method if method == "fixed_effect" else s.params["tau_squared"]]
        try:
            pooled = pool_fn([rows[r].effect for r in included])
        except pooling.PoolingError as e:
            raise RunError(f"step {s.step!r}: {e}") from e
        weights = dict(zip(included, pooled.weight_percents))
        self.pools[s.step] = _Pool(measure, rows, weights, pooled, label)
        self.record(s.step, "estimate", math.exp(pooled.estimate))
        self.record(s.step, "ci95_lower", math.exp(pooled.ci_lower))
        self.record(s.step, "ci95_upper", math.exp(pooled.ci_upper))
        self.record(s.step, "log_estimate", pooled.estimate)
        self.record(s.step, "standard_error", pooled.standard_error)
        self.record(s.step, "z", pooled.z)
        self.record(s.step, "p_value", pooled.p_value)
        self.record(s.step, "studies", len(included))
        self.record(s.step, "not_pooled", len(rows) - len(included))
        for row_id, weight in weights.items():
            self.record(s.step, "weight", weight, rows[row_id].paper_id)

    def heterogeneity(self, s: plan.Step) -> None:
        h = self.pools[s.params["pool"]].pooled.heterogeneity
        self.record(s.step, "q", h.q)
        self.record(s.step, "df", h.df)
        self.record(s.step, "p_value", h.q_p_value)
        self.record(s.step, "tau_squared", h.tau2)
        self.record(s.step, "i_squared", h.i2_percent)
        self.record(s.step, "h_squared", h.h2)

    def forest_plot(self, s: plan.Step) -> None:
        p = self.pools[s.params["pool"]]
        rows = [forest.Row(r.paper_id, r.effect.effect, r.effect.variance, p.weights.get(row_id)) for row_id, r in p.rows.items()]
        self.plots[s.params["file"]] = forest.render(rows, p.pooled, _MEASURES[p.measure][1], p.label)


def run(plan_path: Path, inputs_dir: Path, out_dir: Path, max_file_bytes: int = MAX_FILE_BYTES) -> None:
    steps = plan.load(plan_path)
    if out_dir.exists() and any(out_dir.iterdir()):
        raise RunError(f"output directory {out_dir} is not empty")
    r = _Run(inputs_dir)
    for s in steps:
        getattr(r, s.call)(s)
    outputs = {**r.plots, RESULTS_FILE: results.encode(r.values, r.not_pooled)}
    for name, data in sorted(outputs.items()):
        if len(data) > max_file_bytes:
            raise RunError(f"{name} is {len(data)} bytes, over the {max_file_bytes}-byte limit")
    out_dir.mkdir(parents=True, exist_ok=True)
    for name, data in sorted(outputs.items()):
        (out_dir / name).write_bytes(data)


def _read(inputs_dir: Path, name: str) -> list[tuple[str, str, effects.Table]]:
    try:
        data = (inputs_dir / name).read_bytes()
    except OSError as e:
        raise RunError(f"input {name}: {e.strerror}") from e
    try:
        text = data.decode("utf-8-sig")
    except UnicodeDecodeError as e:
        offset = e.start + (3 if data.startswith(codecs.BOM_UTF8) else 0)
        raise RunError(f"input {name}: not UTF-8: {e.reason} at byte {offset}") from e
    taken = [0]

    def lines() -> Iterator[str]:
        for taken[0], text_line in enumerate(io.StringIO(text, newline=""), start=1):
            yield text_line

    reader = csv.DictReader(lines(), strict=True)
    rows = []
    try:
        for row in reader:
            rows.append((reader.line_num, row))
        header = reader.fieldnames or []
    except csv.Error as e:
        raise RunError(f"input {name} line {taken[0]}: {e}") from e
    for column in COLUMNS:
        if column not in header:
            raise RunError(f"input {name}: no column {column!r}")
    if not rows:
        raise RunError(f"input {name}: no rows")
    out = []
    seen: set[str] = set()
    papers: set[str] = set()
    for line, row in rows:
        where = f"input {name} line {line}"
        if None in row or None in row.values():
            raise RunError(f"{where}: {'more' if None in row else 'fewer'} fields than the header's {len(header)}")
        row_id = row["row_id"]
        if not row_id:
            raise RunError(f"{where}: no row id")
        if row_id in seen:
            raise RunError(f"{where}: row id {row_id!r} repeats")
        seen.add(row_id)
        paper_id = row["paper_id"]
        if not plan.PAPER.fullmatch(paper_id):
            raise RunError(f"{where}: paper id {paper_id!r} is not of the form {plan.PAPER.pattern}")
        if paper_id in papers:
            raise RunError(f"{where}: paper id {paper_id!r} repeats; a study is one paper's row")
        papers.add(paper_id)
        e1, n1, e2, n2 = (_count(row[c], f"{where} column {c!r}") for c in COLUMNS[2:])
        if not (0 <= e1 <= n1 and 0 <= e2 <= n2 and n1 > 0 and n2 > 0):
            raise RunError(f"{where}: events must lie between 0 and a positive total")
        out.append((row_id, paper_id, effects.Table(e1, n1 - e1, e2, n2 - e2)))
    return out


def _count(text: str, where: str) -> int:
    if not re.fullmatch(r"[0-9]+", text):
        raise RunError(f"{where}: {text!r} is not a count")
    return int(text)
