import math

import pytest
from references import BCG, CLASP, RAUDENBUSH, to

from stats import effects, pooling
from stats.effects import Effect


def bcg() -> list[Effect]:
    return [effects.log_risk_ratio(t) for t in BCG]


def test_fixed_effect_matches_bcg():
    # metafor's fsn() example, rma(method="EE") on dat.bcg's log risk ratios, to 4 decimals (I² and H² to 2).
    # https://wviechtb.github.io/metafor/reference/fsn.html
    got = pooling.fixed_effect(bcg())
    h = got.heterogeneity
    assert (got.estimate, got.standard_error, got.z, got.ci_lower, got.ci_upper) == (
        pytest.approx(-0.4303, **to(4)),
        pytest.approx(0.0405, **to(4)),
        pytest.approx(-10.6247, **to(4)),
        pytest.approx(-0.5097, **to(4)),
        pytest.approx(-0.3509, **to(4)),
    )
    assert (h.q, h.df, h.tau2, h.i2_percent, h.h2) == (pytest.approx(152.2330, **to(4)), 12, 0, pytest.approx(92.12, **to(2)), pytest.approx(12.69, **to(2)))
    assert h.q_p_value < 1e-4


def test_reml_matches_bcg():
    # metafor's rma.uni() example, rma(method="REML") on dat.bcg's log risk ratios, to 4 decimals (I² and H² to 2).
    # https://wviechtb.github.io/metafor/reference/rma.uni.html
    got = pooling.reml(bcg())
    h = got.heterogeneity
    assert (got.estimate, got.standard_error, got.z, got.ci_lower, got.ci_upper) == (
        pytest.approx(-0.7145, **to(4)),
        pytest.approx(0.1798, **to(4)),
        pytest.approx(-3.9744, **to(4)),
        pytest.approx(-1.0669, **to(4)),
        pytest.approx(-0.3622, **to(4)),
    )
    assert (h.q, h.tau2, math.sqrt(h.tau2), h.i2_percent, h.h2) == (
        pytest.approx(152.2330, **to(4)),
        pytest.approx(0.3132, **to(4)),
        pytest.approx(0.5597, **to(4)),
        pytest.approx(92.22, **to(2)),
        pytest.approx(12.86, **to(2)),
    )


def test_dersimonian_laird_and_reml_match_clasp():
    # DerSimonian & Kacker (2007), Tables 3–4, reproduced by metafor on CLASP's log odds ratios: τ, μ and SE to 4 decimals.
    # https://www.metafor-project.org/doku.php/analyses:dersimonian2007
    clasp = [effects.log_odds_ratio(t) for t in CLASP]
    for pool, tau, mu, se in [(pooling.dersimonian_laird, 0.2323, -0.3240, 0.1540), (pooling.reml, 0.1843, -0.2980, 0.1343)]:
        got = pool(clasp)
        assert (math.sqrt(got.heterogeneity.tau2), got.estimate, got.standard_error) == (
            pytest.approx(tau, **to(4)),
            pytest.approx(mu, **to(4)),
            pytest.approx(se, **to(4)),
        ), pool.__name__


def test_each_method_matches_raudenbush():
    # Raudenbush (2009), Tables 16.2–16.3, reproduced by metafor: τ², μ, SE, z and CI to 3 decimals; Q to 3, I² to 2.
    # https://www.metafor-project.org/doku.php/analyses:raudenbush2009
    want = {
        pooling.fixed_effect: (0.000, 0.060, 0.036, 1.655, -0.011, 0.132),
        pooling.dersimonian_laird: (0.026, 0.089, 0.056, 1.601, -0.020, 0.199),
        pooling.reml: (0.019, 0.084, 0.052, 1.621, -0.018, 0.185),
    }
    for pool, values in want.items():
        got = pool(RAUDENBUSH)
        assert (got.heterogeneity.tau2, got.estimate, got.standard_error, got.z, got.ci_lower, got.ci_upper) == tuple(
            pytest.approx(v, **to(3)) for v in values
        ), pool.__name__
        assert got.heterogeneity.q == pytest.approx(35.830, **to(3))
        assert got.heterogeneity.q_p_value == pytest.approx(0.007, **to(3))
    assert pooling.dersimonian_laird(RAUDENBUSH).heterogeneity.i2_percent == pytest.approx(49.76, **to(2))
    assert pooling.dersimonian_laird(RAUDENBUSH).heterogeneity.h2 == pytest.approx(1.99, **to(2))


def test_weights_sum_to_a_hundred():
    for pool in (pooling.fixed_effect, pooling.dersimonian_laird, pooling.reml):
        assert math.fsum(pool(bcg()).weight_percents) == pytest.approx(100)


def test_one_study_is_refused():
    with pytest.raises(pooling.PoolingError, match="at least 2"):
        pooling.fixed_effect(bcg()[:1])
