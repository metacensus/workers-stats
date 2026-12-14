"""Published datasets the reference tests compute from, each with where it is printed."""

from stats.effects import Effect, Table

# BCG vaccine trials, Colditz et al. (1994), JAMA 271(9), 698–702: tpos, tneg, cpos, cneg per trial,
# as printed by metadat's dat.bcg, https://wviechtb.github.io/metadat/reference/dat.bcg.html
BCG = [
    Table(4, 119, 11, 128),
    Table(6, 300, 29, 274),
    Table(3, 228, 11, 209),
    Table(62, 13536, 248, 12619),
    Table(33, 5036, 47, 5761),
    Table(180, 1361, 372, 1079),
    Table(8, 2537, 10, 619),
    Table(505, 87886, 499, 87892),
    Table(29, 7470, 45, 7232),
    Table(17, 1699, 65, 1600),
    Table(186, 50448, 141, 27197),
    Table(5, 2493, 3, 2338),
    Table(27, 16886, 29, 17825),
]

# CLASP (1994), as analysed by DerSimonian & Kacker (2007), Contemporary Clinical Trials 28(2), 105–114:
# events and sizes per arm, as printed by https://www.metafor-project.org/doku.php/analyses:dersimonian2007
_CLASP_N1 = [156, 303, 565, 1570, 103, 4659]
_CLASP_N2 = [74, 303, 477, 1565, 105, 4650]
_CLASP_A = [5, 5, 12, 69, 9, 313]
_CLASP_C = [8, 17, 9, 94, 11, 352]
CLASP = [Table(a, n1 - a, c, n2 - c) for a, n1, c, n2 in zip(_CLASP_A, _CLASP_N1, _CLASP_C, _CLASP_N2)]

# Teacher expectancy, Raudenbush (2009), Table 16.1, study 10 at 0.80: yi, vi,
# as printed by https://www.metafor-project.org/doku.php/analyses:raudenbush2009
RAUDENBUSH = [
    Effect(y, v)
    for y, v in [
        (0.03, 0.0156), (0.12, 0.0216), (-0.14, 0.0279), (1.18, 0.1391), (0.26, 0.1362),
        (-0.06, 0.0106), (-0.02, 0.0106), (-0.32, 0.0484), (0.27, 0.0269), (0.80, 0.0630),
        (0.54, 0.0912), (0.18, 0.0497), (-0.02, 0.0835), (0.23, 0.0841), (-0.18, 0.0253),
        (-0.06, 0.0279), (0.30, 0.0193), (0.07, 0.0088), (-0.07, 0.0303),
    ]
]


def to(digits: int) -> dict:
    """pytest.approx's tolerance for a value printed to `digits` decimals."""
    return {"abs": 0.5 * 10**-digits + 1e-12}
