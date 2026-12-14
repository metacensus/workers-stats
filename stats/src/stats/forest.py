"""A forest plot of a ratio as SVG, written by hand so its bytes depend only on its numbers.

The axis is logarithmic and labelled in the ratio. Each study is a row: its ratio and
95% interval, the square sized by its weight; a study not pooled is drawn grey and says
so. The pool is the diamond below.
"""

import math
from dataclasses import dataclass
from xml.sax.saxutils import escape

from stats.pooling import Z, Pooled

ROW = 20
LABEL_WIDTH = 200
PLOT_WIDTH = 320
TEXT_WIDTH = 220
TOP = 40
WIDTH = LABEL_WIDTH + PLOT_WIDTH + TEXT_WIDTH


@dataclass(frozen=True)
class Row:
    """A study: its label, its log ratio and that log's variance, and its weight."""

    study: str
    effect: float
    variance: float
    weight_percent: float | None  # None for a study not pooled


def render(rows: list[Row], pooled: Pooled, axis_label: str, pool_label: str) -> bytes:
    intervals = [(r.effect - Z * math.sqrt(r.variance), r.effect + Z * math.sqrt(r.variance)) for r in rows]
    low = min([0.0, pooled.ci_lower, *(lo for lo, _ in intervals)])
    high = max([0.0, pooled.ci_upper, *(hi for _, hi in intervals)])
    ticks = _ticks(low, high)
    low, high = min(low, ticks[0]), max(high, ticks[-1])

    def x(value: float) -> float:
        return LABEL_WIDTH + PLOT_WIDTH * (value - low) / (high - low)

    max_weight = max(r.weight_percent for r in rows if r.weight_percent is not None)
    pool_y = TOP + ROW * (len(rows) + 1)
    axis_y = pool_y + ROW
    height = axis_y + 3 * ROW
    out = [
        f'<svg xmlns="http://www.w3.org/2000/svg" width="{WIDTH}" height="{height}" viewBox="0 0 {WIDTH} {height}" font-family="sans-serif" font-size="12">',
        f'<rect width="{WIDTH}" height="{height}" fill="#ffffff"/>',
        f'<text x="8" y="{TOP - 16}" font-weight="bold">Study</text>',
        f'<text x="{LABEL_WIDTH + PLOT_WIDTH + 8}" y="{TOP - 16}" font-weight="bold">Estimate [95% CI]  Weight</text>',
        f'<line x1="{_n(x(0.0))}" y1="{TOP - 8}" x2="{_n(x(0.0))}" y2="{axis_y}" stroke="#888888" stroke-dasharray="3,3"/>',
    ]
    for i, (row, (lo, hi)) in enumerate(zip(rows, intervals)):
        y = TOP + ROW * i + ROW / 2
        pooled_row = row.weight_percent is not None
        colour = "#000000" if pooled_row else "#999999"
        out.append(f'<text x="8" y="{_n(y + 4)}" fill="{colour}">{escape(row.study)}</text>')
        out.append(f'<line x1="{_n(x(lo))}" y1="{_n(y)}" x2="{_n(x(hi))}" y2="{_n(y)}" stroke="{colour}"/>')
        if pooled_row:
            side = 4 + 8 * math.sqrt(row.weight_percent / max_weight)
            out.append(f'<rect x="{_n(x(row.effect) - side / 2)}" y="{_n(y - side / 2)}" width="{_n(side)}" height="{_n(side)}" fill="{colour}"/>')
            note = f"{row.weight_percent:.1f}%"
        else:
            out.append(f'<circle cx="{_n(x(row.effect))}" cy="{_n(y)}" r="3" fill="none" stroke="{colour}"/>')
            note = "not pooled"
        out.append(f'<text x="{LABEL_WIDTH + PLOT_WIDTH + 8}" y="{_n(y + 4)}" fill="{colour}">{_interval(row.effect, lo, hi)}  {note}</text>')
    py = pool_y + ROW / 2
    out.append(
        f'<polygon points="{_n(x(pooled.ci_lower))},{_n(py)} {_n(x(pooled.estimate))},{_n(py - 6)} '
        f'{_n(x(pooled.ci_upper))},{_n(py)} {_n(x(pooled.estimate))},{_n(py + 6)}" fill="#000000"/>'
    )
    out.append(f'<text x="8" y="{_n(py + 4)}" font-weight="bold">{escape(pool_label)}</text>')
    out.append(
        f'<text x="{LABEL_WIDTH + PLOT_WIDTH + 8}" y="{_n(py + 4)}" font-weight="bold">'
        f"{_interval(pooled.estimate, pooled.ci_lower, pooled.ci_upper)}  100%</text>"
    )
    out.append(f'<line x1="{LABEL_WIDTH}" y1="{axis_y}" x2="{LABEL_WIDTH + PLOT_WIDTH}" y2="{axis_y}" stroke="#000000"/>')
    for t in ticks:
        out.append(f'<line x1="{_n(x(t))}" y1="{axis_y}" x2="{_n(x(t))}" y2="{axis_y + 5}" stroke="#000000"/>')
        out.append(f'<text x="{_n(x(t))}" y="{axis_y + 18}" text-anchor="middle">{_tick(t)}</text>')
    out.append(f'<text x="{LABEL_WIDTH + PLOT_WIDTH / 2}" y="{axis_y + 38}" text-anchor="middle">{escape(axis_label)}</text>')
    out.append("</svg>")
    return ("\n".join(out) + "\n").encode()


def _ticks(low: float, high: float) -> list[float]:
    """The logs of the ratios 1, 2 and 5 times a power of ten between the ratios at low and high, and one beyond each."""
    ratios = [m * 10.0**k for k in range(math.floor(low / math.log(10)) - 1, math.ceil(high / math.log(10)) + 1) for m in (1, 2, 5)]
    logs = [math.log(r) for r in ratios]
    inside = [t for t in logs if low <= t <= high]
    below = [t for t in logs if t < low]
    above = [t for t in logs if t > high]
    return below[-1:] + inside + above[:1]


def _n(value: float) -> str:
    return f"{value:.2f}"


def _tick(log: float) -> str:
    return f"{math.exp(log):.3g}"


def _interval(effect: float, lo: float, hi: float) -> str:
    return f"{math.exp(effect):.2f} [{math.exp(lo):.2f}, {math.exp(hi):.2f}]"
