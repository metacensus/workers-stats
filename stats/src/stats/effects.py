"""A study's log ratio and its sampling variance from a 2×2 table, as metafor's escalc computes them.

A table with a zero cell has 1/2 added to each of its cells first, as escalc does by default.
"""

import math
from dataclasses import dataclass


@dataclass(frozen=True)
class Effect:
    """An effect on the log scale and its sampling variance, finite and positive."""

    effect: float
    variance: float

    def __post_init__(self) -> None:
        if not (math.isfinite(self.effect) and math.isfinite(self.variance) and self.variance > 0):
            raise ValueError(f"an effect of {self.effect} with variance {self.variance} is no finite effect with a positive variance")


@dataclass(frozen=True)
class Table:
    """A 2×2 table's four cells: events and non-events in the treatment and control arms."""

    treatment_events: float
    treatment_non_events: float
    control_events: float
    control_non_events: float

    def has_zero(self) -> bool:
        return 0 in (self.treatment_events, self.treatment_non_events, self.control_events, self.control_non_events)

    def corrected(self) -> "Table":
        """The table with 1/2 added to each cell when any cell is zero."""
        if not self.has_zero():
            return self
        return Table(self.treatment_events + 0.5, self.treatment_non_events + 0.5, self.control_events + 0.5, self.control_non_events + 0.5)


def log_risk_ratio(table: Table) -> Effect:
    t = table.corrected()
    n1 = t.treatment_events + t.treatment_non_events
    n2 = t.control_events + t.control_non_events
    return Effect(
        effect=math.log(t.treatment_events / n1) - math.log(t.control_events / n2),
        variance=1 / t.treatment_events - 1 / n1 + 1 / t.control_events - 1 / n2,
    )


def log_odds_ratio(table: Table) -> Effect:
    t = table.corrected()
    return Effect(
        effect=math.log(t.treatment_events * t.control_non_events / (t.treatment_non_events * t.control_events)),
        variance=1 / t.treatment_events + 1 / t.treatment_non_events + 1 / t.control_events + 1 / t.control_non_events,
    )
