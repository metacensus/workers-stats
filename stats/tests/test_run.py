import csv
import json
import shutil
from pathlib import Path

import pytest

from stats import cli, plan, results
from stats.run import RunError, run

FIXTURE = Path(__file__).parent.parent / "fixtures" / "bcg"
PLAN = FIXTURE / "plan.json"
INPUTS = FIXTURE / "inputs"


def values(out: Path) -> dict[str, str]:
    document = json.loads((out / "results.json").read_bytes())
    return {v["ref"]: v["value"] for v in document["values"]}


def test_fixture_runs_to_results_and_plots(tmp_path):
    run(PLAN, INPUTS, tmp_path / "out")
    assert sorted(p.name for p in (tmp_path / "out").iterdir()) == ["bcg-or.svg", "bcg-rr.svg", "results.json"]
    got = values(tmp_path / "out")
    # rma(method="REML") on dat.bcg's log risk ratios, https://wviechtb.github.io/metafor/reference/rma.uni.html:
    # estimate -0.7145 [-1.0669, -0.3622], tau^2 0.3132, I^2 92.22%, Q(12) 152.2330.
    assert float(got["s4/log_estimate"]) == pytest.approx(-0.7145, abs=5e-5)
    assert float(got["s5/tau_squared"]) == pytest.approx(0.3132, abs=5e-5)
    assert float(got["s5/i_squared"]) == pytest.approx(92.22, abs=5e-3)
    assert float(got["s5/q"]) == pytest.approx(152.2330, abs=5e-5)
    assert got["s5/df"] == "12"
    # The same fit's average risk ratio with its 95% CI, predict(res, transf=exp): 0.4894 [0.3441, 0.6962].
    # https://wviechtb.github.io/metadat/reference/dat.bcg.html
    assert [float(got[f"s4/{n}"]) for n in ("estimate", "ci95_lower", "ci95_upper")] == [
        pytest.approx(v, abs=5e-5) for v in (0.4894, 0.3441, 0.6962)
    ]
    # escalc(measure="RR") on dat.bcg, the same page: trial 1's yi -0.8893.
    assert float(got["s1/log_estimate/aronson-1948"]) == pytest.approx(-0.8893, abs=5e-5)
    assert got["s1/rows"] == "13"
    assert {
        "s4/weight/aronson-1948",
        "s1/estimate/aronson-1948",
        "s1/ci95_lower/aronson-1948",
        "s1/ci95_upper/aronson-1948",
        "s5/p_value",
    } <= set(got)
    assert all("e" not in v and v.lstrip("-").replace(".", "").isdigit() for v in got.values())
    document = json.loads((tmp_path / "out" / "results.json").read_bytes())
    assert document["library"] == "stats-0.1.0"
    assert [v["ref"] for v in document["values"]] == sorted(got)


def test_results_are_byte_identical_across_runs(tmp_path):
    run(PLAN, INPUTS, tmp_path / "a")
    run(PLAN, INPUTS, tmp_path / "b")
    for name in ("results.json", "bcg-rr.svg", "bcg-or.svg"):
        assert (tmp_path / "a" / name).read_bytes() == (tmp_path / "b" / name).read_bytes(), name
    assert str(tmp_path).encode() not in (tmp_path / "a" / "results.json").read_bytes()
    # The fixture's results.json is the run's output, which make test-image holds the image to;
    # a change to what the library records rewrites it from a run.
    assert (tmp_path / "a" / "results.json").read_bytes() == (FIXTURE / "results.json").read_bytes()


def test_a_row_marked_not_poolable_is_reported_not_pooled(tmp_path):
    run(PLAN, INPUTS, tmp_path / "out")
    document = json.loads((tmp_path / "out" / "results.json").read_bytes())
    assert document["notPooled"] == [{"paperId": "tpt-madras-1980", "reason": "Declined", "rowId": "bcg-08", "step": "s8"}]
    got = values(tmp_path / "out")
    assert (got["s9/studies"], got["s9/not_pooled"]) == ("12", "1")
    assert "s9/weight/tpt-madras-1980" not in got
    assert "s7/estimate/tpt-madras-1980" in got
    assert b"not pooled" in (tmp_path / "out" / "bcg-or.svg").read_bytes()


def test_marking_every_row_leaves_nothing_to_pool(tmp_path):
    p = json.loads(PLAN.read_text())
    p[7]["params"] = [{"name": "effect_sizes", "value": "s7"}, {"name": "reason", "value": "mixed_adjustment"}]
    (tmp_path / "plan.json").write_text(json.dumps(p))
    with pytest.raises(RunError, match="step 's9': pooling needs at least 2 studies, got 0"):
        run(tmp_path / "plan.json", INPUTS, tmp_path / "out")


def test_an_output_over_the_limit_fails_naming_it(tmp_path):
    with pytest.raises(RunError, match=r"results\.json is \d+ bytes, over the 16384-byte limit"):
        run(PLAN, INPUTS, tmp_path / "out", max_file_bytes=16384)
    assert not (tmp_path / "out").exists()


def test_a_nonempty_output_directory_is_refused(tmp_path):
    (tmp_path / "stale").write_text("")
    with pytest.raises(RunError, match="not empty"):
        run(PLAN, INPUTS, tmp_path)


def test_a_marked_row_missing_from_its_effect_sizes_fails(tmp_path):
    p = json.loads(PLAN.read_text())
    p[7]["params"][2]["value"] = "nobody"
    (tmp_path / "plan.json").write_text(json.dumps(p))
    with pytest.raises(RunError, match="step 's8': row 'nobody' is not in 's7'"):
        run(tmp_path / "plan.json", INPUTS, tmp_path / "out")


def test_a_row_id_with_a_slash_runs_and_is_marked(tmp_path):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    csv = inputs / "bcg.csv"
    csv.write_text(csv.read_text().replace("\nbcg-08,", "\nresult/bcg 08,"))
    p = json.loads(PLAN.read_text())
    (marked,) = (param for s in p if s["call"] == "not_poolable" for param in s["params"] if param["name"] == "row")
    marked["value"] = "result/bcg 08"
    (tmp_path / "plan.json").write_text(json.dumps(p))
    run(tmp_path / "plan.json", inputs, tmp_path / "out")
    got = json.loads((tmp_path / "out" / "results.json").read_bytes())
    want = json.loads((FIXTURE / "results.json").read_bytes())
    assert got["values"] == want["values"]
    assert [n["rowId"] for n in got["notPooled"]] == ["result/bcg 08"]


@pytest.mark.parametrize(
    ("row", "message"),
    [
        ("extra,extra-1999,4.5,10,1,10", "line 15 column 'treatment_events': '4.5' is not a count"),
        ("bcg-01,again-1999,1,10,1,10", "line 15: row id 'bcg-01' repeats"),
        (",empty-1999,1,10,1,10", "line 15: no row id"),
        ("extra,,1,10,1,10", "line 15: paper id '' is not of the form"),
        ("extra,a/b,1,10,1,10", "line 15: paper id 'a/b' is not of the form"),
        ("extra,aronson-1948,1,10,1,10", "line 15: paper id 'aronson-1948' repeats"),
        ("extra,extra-1999,11,10,1,10", "events must lie between 0 and a positive total"),
    ],
)
def test_a_bad_input_row_fails_naming_it(tmp_path, row, message):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    with (inputs / "bcg.csv").open("a") as f:
        f.write(row + "\n")
    with pytest.raises(RunError, match=message):
        run(PLAN, inputs, tmp_path / "out")


def test_decimal_is_plain_and_fixed():
    assert results.decimal(1.99676459085e-26) == "0.0000000000000000000000000199676459085"
    assert results.decimal(-0.0) == "0"
    assert results.decimal(12.0) == "12"
    assert results.decimal(12) == "12"
    assert results.decimal(-0.714117222073123) == "-0.714117222073"


def test_cli_exit_codes(tmp_path, capsys):
    assert cli.main([str(PLAN), str(INPUTS), str(tmp_path / "ok")]) == 0
    assert cli.main([str(PLAN), str(INPUTS), str(tmp_path / "ok")]) == 1
    assert "not empty" in capsys.readouterr().err
    assert cli.main([str(PLAN), str(tmp_path / "missing"), str(tmp_path / "out")]) == 1
    assert "bcg.csv" in capsys.readouterr().err
    assert cli.main([]) == 2


def test_cli_refuses_input_that_is_not_utf8(tmp_path, capsys):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    with (inputs / "bcg.csv").open("ab") as f:
        f.write(b"extra,\xff,1,10,1,10\n")
    assert cli.main([str(PLAN), str(inputs), str(tmp_path / "out")]) == 1
    assert "input bcg.csv: not UTF-8" in capsys.readouterr().err


@pytest.mark.parametrize("row", ["extra,extra-1999,1,10,1", "extra,extra-1999,1,10,1,10,7"])
def test_cli_refuses_a_row_of_the_wrong_width(tmp_path, capsys, row):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    with (inputs / "bcg.csv").open("a") as f:
        f.write(row + "\n")
    assert cli.main([str(PLAN), str(inputs), str(tmp_path / "out")]) == 1
    err = capsys.readouterr().err
    assert "input bcg.csv line 15: " in err
    assert ("fewer" if row.count(",") < 5 else "more") + " fields than the header's 6" in err


def test_cli_refuses_a_plan_that_is_not_utf8(tmp_path, capsys):
    path = tmp_path / "plan.json"
    path.write_bytes(b'[{"step": "\xff"}]')
    assert cli.main([str(path), str(INPUTS), str(tmp_path / "out")]) == 1
    assert "plan plan.json is not UTF-8" in capsys.readouterr().err


def test_a_row_after_a_quoted_newline_is_named_by_its_true_line(tmp_path, capsys):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    with (inputs / "bcg.csv").open("a") as f:
        f.write('"two\nlines",extra-1999,1,10,1,10\nshort,extra-2000,1,10,1\n')
    assert cli.main([str(PLAN), str(inputs), str(tmp_path / "out")]) == 1
    assert "input bcg.csv line 17: fewer fields" in capsys.readouterr().err


def test_a_csv_field_over_the_limit_is_refused_naming_its_line(tmp_path, capsys):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    with (inputs / "bcg.csv").open("a") as f:
        f.write("extra," + "x" * (csv.field_size_limit() + 1) + ",1,10,1,10\n")
    assert cli.main([str(PLAN), str(inputs), str(tmp_path / "out")]) == 1
    assert "input bcg.csv line 15: " in capsys.readouterr().err


def test_a_csv_error_after_blank_lines_is_named_by_its_true_line(tmp_path, capsys):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    with (inputs / "bcg.csv").open("a") as f:
        f.write("\n\nextra," + "x" * (csv.field_size_limit() + 1) + ",1,10,1,10\n")
    assert cli.main([str(PLAN), str(inputs), str(tmp_path / "out")]) == 1
    assert "input bcg.csv line 17: " in capsys.readouterr().err


def test_junk_after_a_closing_quote_is_refused_naming_its_line(tmp_path, capsys):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    with (inputs / "bcg.csv").open("a") as f:
        f.write('extra,"x"y,1,10,1,10\n')
    assert cli.main([str(PLAN), str(inputs), str(tmp_path / "out")]) == 1
    assert "input bcg.csv line 15: " in capsys.readouterr().err


def test_a_utf8_bom_in_the_plan_or_an_input_is_accepted(tmp_path):
    inputs = tmp_path / "inputs"
    shutil.copytree(INPUTS, inputs)
    csv = inputs / "bcg.csv"
    csv.write_bytes(b"\xef\xbb\xbf" + csv.read_bytes())
    plan = tmp_path / "plan.json"
    plan.write_bytes(b"\xef\xbb\xbf" + PLAN.read_bytes())
    run(plan, inputs, tmp_path / "out")
    assert values(tmp_path / "out") == values(FIXTURE)


def test_cli_prints_the_registry(capsys):
    assert cli.main(["--calls"]) == 0
    printed = json.loads(capsys.readouterr().out)
    assert printed == plan.registry()
    assert list(printed) == list(plan.CALLS)


def test_cli_checks_a_plan_alone(tmp_path, capsys):
    assert cli.main(["--check", str(PLAN)]) == 0
    bad = tmp_path / "plan.json"
    bad.write_text(json.dumps([{"step": "s1", "call": "effect_sizes", "params": [{"name": "input", "value": "rows.csv"}, {"name": "measure", "value": "hazard_ratio"}]}]))
    assert cli.main(["--check", str(bad)]) == 1
    assert "param 'measure'" in capsys.readouterr().err
    assert cli.main(["--check"]) == 2
