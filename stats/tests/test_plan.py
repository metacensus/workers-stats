import copy
import json
import re
from pathlib import Path

import pytest

from stats import plan
from stats.plan import PlanError
from stats.run import _Run

FIXTURE = Path(__file__).parent.parent / "fixtures" / "bcg" / "plan.json"
CALLS = Path(__file__).parent.parent / "fixtures" / "calls.json"


def fixture() -> list:
    return json.loads(FIXTURE.read_text())


def param(step: dict, name: str) -> dict:
    return next(p for p in step["params"] if p["name"] == name)


def test_fixture_decodes_with_defaults():
    steps = plan.load(FIXTURE)
    assert [s.call for s in steps[:6]] == ["effect_sizes", "pool", "pool", "pool", "heterogeneity", "forest_plot"]
    assert steps[3].params == {"effect_sizes": "s1", "method": "random_effects", "tau_squared": "reml"}
    assert steps[7].params == {"effect_sizes": "s7", "reason": "declined", "row": "bcg-08"}


def test_every_call_runs():
    assert all(callable(getattr(_Run, call, None)) for call in plan.CALLS)


@pytest.mark.parametrize(
    ("edit", "message"),
    [
        (lambda p: p[0].update(version=1), "plan[0]: unknown field 'version'"),
        (lambda p: p[1].update(call="meta_regression"), "step 's2': unknown call 'meta_regression'"),
        (lambda p: p[1].pop("call"), "step 's2'.call: want a non-empty string, got null"),
        (lambda p: p[1]["params"].append({"name": "weights", "value": "equal"}), "step 's2': unknown param 'weights' for pool"),
        (lambda p: p[1]["params"].append({"name": "method", "value": "fixed_effect"}), "step 's2': param 'method' repeats"),
        (lambda p: p[1]["params"][0].update(kind="x"), "step 's2'.params[0]: unknown field 'kind'"),
        (lambda p: p[0]["params"].pop(), "step 's1': missing param 'measure' for effect_sizes"),
        (lambda p: param(p[0], "measure").update(value="hazard_ratio"), "step 's1': param 'measure': 'hazard_ratio': want one of odds_ratio, risk_ratio"),
        (lambda p: param(p[0], "measure").update(value=""), "step 's1': param 'measure': '': want one of"),
        (lambda p: param(p[0], "measure").update(value=2), "step 's1': param 'measure': want a string, got 2"),
        (lambda p: param(p[1], "method").update(value="RandomEffects"), "param 'method': 'RandomEffects': want one of fixed_effect, random_effects"),
        (lambda p: p[1].update(step="s1"), "plan[1].step: 's1' repeats an earlier step's key"),
        (lambda p: p[1].update(step="s/2"), "is not a key of the form"),
        (lambda p: param(p[1], "effect_sizes").update(value="s9"), "step 's2': param 'effect_sizes': 's9' is no earlier effect_sizes step"),
        (lambda p: param(p[4], "pool").update(value="s1"), "step 's5': param 'pool': 's1' is no earlier pool step"),
        (lambda p: param(p[0], "input").update(value="../secrets.csv"), "param 'input': '../secrets.csv': want a value of the form"),
        (lambda p: param(p[5], "file").update(value="results.json"), "param 'file': 'results.json': want a value of the form"),
        (lambda p: param(p[10], "file").update(value="bcg-rr.svg"), "file 'bcg-rr.svg' is written by an earlier step"),
        (lambda p: p[1]["params"].append({"name": "tau_squared", "value": "reml"}), "param 'tau_squared' is for random_effects alone"),
        (lambda p: param(p[7], "effect_sizes").update(value="s1"), "step 's8': comes after a pool over 's1'"),
        (lambda p: p.insert(8, {**p[7], "step": "s8b"}), "step 's8b': marks a row of 's7' that 's8' marks"),
        (lambda p: p.insert(8, {**p[7], "step": "s8b", "params": p[7]["params"][:2]}), "step 's8b': marks a row of 's7' that 's8' marks"),
        (lambda p: p.insert(7, {**p[7], "step": "s8a", "params": p[7]["params"][:2]}), "step 's8': marks a row of 's7' that 's8a' marks"),
        (lambda p: (p[7].update(params=p[7]["params"][:2]), p.insert(8, {**p[7], "step": "s8b"})), "step 's8b': marks a row of 's7' that 's8' marks"),
        (lambda p: p[7].update(params=p[7]["params"][:2]), "step 's9': pools 's7', every row of which 's8' marks"),
        (lambda p: param(p[7], "reason").update(value="Declined"), "param 'reason': 'Declined': want one of"),
        (lambda p: p[2]["params"].reverse(), "step 's3': params out of order; pool takes effect_sizes, method, tau_squared"),
        (lambda p: p.clear(), "plan: want a non-empty list of steps"),
    ],
)
def test_refused_naming_what(edit, message):
    p = copy.deepcopy(fixture())
    edit(p)
    with pytest.raises(PlanError, match=re.escape(message)):
        plan.parse(p)


@pytest.mark.parametrize(
    "edit",
    [
        lambda p: p.insert(8, {**p[7], "step": "s8b", "params": [*p[7]["params"][:2], {"name": "row", "value": "bcg-09"}]}),
        lambda p: p.insert(1, {**p[7], "step": "s1b", "params": [{"name": "effect_sizes", "value": "s1"}, *p[7]["params"][1:]]}),
        lambda p: p.extend([{**p[6], "step": "s12"}, {**p[7], "step": "s13", "params": [{"name": "effect_sizes", "value": "s12"}, p[7]["params"][1]]}]),
    ],
    ids=["distinct rows of one source", "the same row of another source", "every row of a source not pooled after"],
)
def test_marks_that_do_not_overlap_are_accepted(edit):
    p = copy.deepcopy(fixture())
    edit(p)
    plan.parse(p)


def test_a_repeated_key_is_refused(tmp_path):
    path = tmp_path / "plan.json"
    path.write_text('[{"step": "s1", "step": "s2", "call": "heterogeneity"}]')
    with pytest.raises(PlanError, match="key 'step' repeats"):
        plan.load(path)


def test_not_json_is_refused(tmp_path):
    path = tmp_path / "plan.json"
    path.write_text("[")
    with pytest.raises(PlanError, match="not JSON"):
        plan.load(path)


def test_a_bad_byte_after_a_bom_is_named_by_its_file_offset(tmp_path):
    path = tmp_path / "plan.json"
    path.write_bytes(b"\xef\xbb\xbf[\xff]")
    with pytest.raises(PlanError, match="plan plan.json is not UTF-8: .* at byte 4"):
        plan.load(path)


def test_reads_names_only_its_calls_parameters():
    assert list(plan.READS) == list(plan.CALLS)
    for call, sentence in plan.READS.items():
        names = {p.name for p in plan.CALLS[call]}
        braced = set(re.findall(r"\{([^{}]*)\}", sentence))
        assert braced <= names, (call, braced - names)
        assert not re.search(r"[{}]", re.sub(r"\{[^{}]*\}", "", sentence)), call


def test_registry_says_what_each_parameter_takes():
    got = {item["call"]: item for item in plan.registry()["items"]}
    assert list(got) == list(plan.CALLS)
    assert got["effect_sizes"] == {
        "call": "effect_sizes",
        "reads": plan.READS["effect_sizes"],
        "params": [
            {"name": "input", "required": True, "pattern": plan.INPUT_FILE.pattern},
            {"name": "measure", "required": True, "oneOf": ["odds_ratio", "risk_ratio"]},
        ],
    }
    assert got["pool"]["params"][0] == {"name": "effect_sizes", "required": True, "refers": "effect_sizes"}
    assert got["pool"]["params"][1] == {"name": "method", "defaultValue": "random_effects", "oneOf": ["fixed_effect", "random_effects"]}
    assert got["not_poolable"]["params"][2] == {"name": "row"}


def test_registry_values_have_their_fields_json_types():
    for item in json.loads(json.dumps(plan.registry()))["items"]:
        assert isinstance(item["call"], str)
        assert isinstance(item["reads"], str)
        for p in item["params"]:
            assert p.get("required", True) is True, p
            for key in ("defaultValue", "pattern", "refers"):
                assert isinstance(p.get(key, ""), str), (item["call"], p)
            assert isinstance(p.get("oneOf", []), list) and all(isinstance(v, str) for v in p.get("oneOf", [])), p


def test_registry_is_the_calls_both_runners_hold():
    assert CALLS.read_text() == json.dumps(plan.registry(), indent=2) + "\n"
