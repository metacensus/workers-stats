import pytest
from references import BCG, CLASP, to

from stats import effects
from stats.effects import Table


def test_log_risk_ratio_matches_bcg():
    # metadat's dat.bcg, escalc(measure="RR"): yi and vi per trial, to 4 decimals.
    # https://wviechtb.github.io/metadat/reference/dat.bcg.html
    want = [
        (-0.8893, 0.3256), (-1.5854, 0.1946), (-1.3481, 0.4154), (-1.4416, 0.0200), (-0.2175, 0.0512),
        (-0.7861, 0.0069), (-1.6209, 0.2230), (0.0120, 0.0040), (-0.4694, 0.0564), (-1.3713, 0.0730),
        (-0.3394, 0.0124), (0.4459, 0.5325), (-0.0173, 0.0714),
    ]
    got = [effects.log_risk_ratio(t) for t in BCG]
    assert [(e.effect, e.variance) for e in got] == [(pytest.approx(y, **to(4)), pytest.approx(v, **to(4))) for y, v in want]


def test_log_odds_ratio_matches_clasp():
    # escalc(measure="OR") on CLASP: yi and vi per trial, to 4 decimals.
    # https://www.metafor-project.org/doku.php/analyses:dersimonian2007
    want = [(-1.2976, 0.3468), (-1.2649, 0.2657), (0.1208, 0.1984), (-0.3294, 0.0265), (-0.2007, 0.2233), (-0.1285, 0.0065)]
    got = [effects.log_odds_ratio(t) for t in CLASP]
    assert [(e.effect, e.variance) for e in got] == [(pytest.approx(y, **to(4)), pytest.approx(v, **to(4))) for y, v in want]


def test_zero_cell_adds_a_half_to_each_cell():
    assert effects.log_odds_ratio(Table(0, 10, 5, 5)) == effects.log_odds_ratio(Table(0.5, 10.5, 5.5, 5.5))
    assert effects.log_risk_ratio(Table(0, 10, 5, 5)) == effects.log_risk_ratio(Table(0.5, 10.5, 5.5, 5.5))


def test_an_effect_without_a_positive_variance_is_refused():
    with pytest.raises(ValueError, match="positive variance"):
        effects.Effect(0.1, 0.0)
