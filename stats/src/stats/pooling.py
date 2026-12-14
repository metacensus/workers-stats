"""Inverse-variance pooling of effect sizes and its heterogeneity, as metafor's rma.uni computes them.

Q is Cochran's, always with fixed-effect weights. I² and H² follow metafor's general
definitions: from Q for the fixed-effect model, and from τ² against the typical
sampling variance for a random-effects model, which for DerSimonian–Laird equal the
conventional (Q − df)/Q and Q/df. Confidence intervals are 95% and normal.
"""

import math
from collections.abc import Sequence
from dataclasses import dataclass

from scipy import stats as scipy_stats

from stats.effects import Effect

LEVEL = 0.95
Z = float(scipy_stats.norm.ppf(1 - (1 - LEVEL) / 2))

# Fisher scoring stops once τ² moves less than this, and fails past the iteration cap.
_REML_TOLERANCE = 1e-10
_REML_MAX_ITERATIONS = 100


class PoolingError(ValueError):
    """Pooling cannot proceed on these effects."""


@dataclass(frozen=True)
class Heterogeneity:
    """Cochran's Q with its degrees of freedom and p-value, τ², I² as a percent, and H²."""

    q: float
    df: int
    q_p_value: float
    tau2: float
    i2_percent: float
    h2: float


@dataclass(frozen=True)
class Pooled:
    """A pooled estimate, its standard error, z test and confidence interval, each study's weight as a percent, and its heterogeneity."""

    estimate: float
    standard_error: float
    z: float
    p_value: float
    ci_lower: float
    ci_upper: float
    weight_percents: tuple[float, ...]
    heterogeneity: Heterogeneity


def fixed_effect(effects: Sequence[Effect]) -> Pooled:
    _check(effects)
    q, df, _ = _q(effects)
    i2 = max(0.0, (q - df) / q) if q > 0 else 0.0
    return _pool(effects, 0.0, q, df, i2_percent=100 * i2, h2=q / df)


def dersimonian_laird(effects: Sequence[Effect]) -> Pooled:
    _check(effects)
    return _random(effects, _dl_tau2(effects))


def reml(effects: Sequence[Effect]) -> Pooled:
    """Random effects, τ² by restricted maximum likelihood through Fisher scoring from the DerSimonian–Laird value."""
    _check(effects)
    y = [e.effect for e in effects]
    v = [e.variance for e in effects]
    tau2 = _dl_tau2(effects)
    for _ in range(_REML_MAX_ITERATIONS):
        w = [1 / (vi + tau2) for vi in v]
        sw = math.fsum(w)
        sw2 = math.fsum(wi**2 for wi in w)
        sw3 = math.fsum(wi**3 for wi in w)
        mu = math.fsum(wi * yi for wi, yi in zip(w, y)) / sw
        trace_p = sw - sw2 / sw
        trace_pp = sw2 - 2 * sw3 / sw + (sw2 / sw) ** 2
        ypy = math.fsum(wi**2 * (yi - mu) ** 2 for wi, yi in zip(w, y))
        updated = max(0.0, tau2 + (ypy - trace_p) / trace_pp)
        if abs(updated - tau2) < _REML_TOLERANCE:
            return _random(effects, updated)
        tau2 = updated
    raise PoolingError(f"REML did not converge in {_REML_MAX_ITERATIONS} iterations")


def _check(effects: Sequence[Effect]) -> None:
    if len(effects) < 2:
        raise PoolingError(f"pooling needs at least 2 studies, got {len(effects)}")
    for e in effects:
        if not (math.isfinite(e.effect) and math.isfinite(e.variance) and e.variance > 0):
            raise PoolingError(f"an effect of {e.effect} with variance {e.variance} cannot be pooled")


def _q(effects: Sequence[Effect]) -> tuple[float, int, float]:
    """Cochran's Q, its degrees of freedom, and the typical sampling variance."""
    w = [1 / e.variance for e in effects]
    sw = math.fsum(w)
    mu = math.fsum(wi * e.effect for wi, e in zip(w, effects)) / sw
    q = math.fsum(wi * (e.effect - mu) ** 2 for wi, e in zip(w, effects))
    df = len(effects) - 1
    s2 = df * sw / (sw**2 - math.fsum(wi**2 for wi in w))
    return q, df, s2


def _dl_tau2(effects: Sequence[Effect]) -> float:
    q, df, _ = _q(effects)
    w = [1 / e.variance for e in effects]
    sw = math.fsum(w)
    return max(0.0, (q - df) / (sw - math.fsum(wi**2 for wi in w) / sw))


def _random(effects: Sequence[Effect], tau2: float) -> Pooled:
    q, df, s2 = _q(effects)
    return _pool(effects, tau2, q, df, i2_percent=100 * tau2 / (tau2 + s2), h2=(tau2 + s2) / s2)


def _pool(effects: Sequence[Effect], tau2: float, q: float, df: int, i2_percent: float, h2: float) -> Pooled:
    w = [1 / (e.variance + tau2) for e in effects]
    sw = math.fsum(w)
    estimate = math.fsum(wi * e.effect for wi, e in zip(w, effects)) / sw
    se = math.sqrt(1 / sw)
    z = estimate / se
    return Pooled(
        estimate=estimate,
        standard_error=se,
        z=z,
        p_value=float(2 * scipy_stats.norm.sf(abs(z))),
        ci_lower=estimate - Z * se,
        ci_upper=estimate + Z * se,
        weight_percents=tuple(100 * wi / sw for wi in w),
        heterogeneity=Heterogeneity(
            q=q,
            df=df,
            q_p_value=float(scipy_stats.chi2.sf(q, df)),
            tau2=tau2,
            i2_percent=i2_percent,
            h2=h2,
        ),
    )
