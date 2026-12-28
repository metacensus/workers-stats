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


BRACE = re.compile(r"\{([^{}]*)\}")


def brace_loops(items: list) -> list[list[tuple[str, str]]]:
    """The loops among a registry's braces, as `AnalysisCall.reads` reads them.

    A node is one parameter of one call. A parameter's choices lead, through each brace in
    their `reads`, to the parameter the brace reads: `{p}` to the call's own p, `{p.q}` along
    p's `refers` to q of the call it names, and so on. A loop is a path from a node back to
    itself. A brace naming no parameter, or a step along a parameter with no `refers`, fails.
    """
    calls = {item["call"]: {p["name"]: p for p in item["params"]} for item in items}

    def target(call: str, path: str) -> tuple[str, str]:
        *through, last = path.split(".")
        for name in through:
            assert name in calls[call], f"{call}: {{{path}}} names no parameter {name}"
            assert calls[call][name].get("refers"), f"{call}: {{{path}}} steps along {name}, which refers to no call"
            call = calls[call][name]["refers"]
            assert call in calls, f"{{{path}}} steps along {name}, which refers to {call}, no call of the registry"
        assert last in calls[call], f"{{{path}}} names no parameter {last} of {call}"
        return call, last

    def braces(call: str, sentence: str) -> list[tuple[str, str]]:
        assert not re.search(r"[{}]", BRACE.sub("", sentence)), f"{call}: unbalanced brace in {sentence!r}"
        return [target(call, path) for path in BRACE.findall(sentence)]

    leads = {
        (call, name): [t for c in p.get("choices", []) for t in braces(call, c["reads"])]
        for call, params in calls.items()
        for name, p in params.items()
    }
    for item in items:
        braces(item["call"], item["reads"])
    loops = []
    for start in leads:
        seen: set[tuple[str, str]] = set()
        stack = [[start, t] for t in leads[start]]
        while stack:
            path = stack.pop()
            if path[-1] == start:
                loops.append(path)
                break
            if path[-1] not in seen:
                seen.add(path[-1])
                stack.extend([*path, t] for t in leads[path[-1]])
    return loops


def test_no_calls_braces_loop():
    assert brace_loops(plan.registry()["items"]) == []


def choices(items: dict, call: str, name: str, reads: str) -> None:
    next(p for p in items[call]["params"] if p["name"] == name)["choices"] = [{"value": "v", "reads": reads}]


def refer(items: dict, call: str, name: str, to: str) -> None:
    items[call]["params"].append({"name": name, "refers": to})


def seeded(edit) -> list:
    items = {item["call"]: item for item in copy.deepcopy(plan.registry()["items"])}
    edit(items)
    return list(items.values())


@pytest.mark.parametrize(
    ("edit", "loop"),
    [
        (lambda c: choices(c, "pool", "tau_squared", "by {tau_squared}"), [("pool", "tau_squared"), ("pool", "tau_squared")]),
        (
            lambda c: choices(c, "pool", "tau_squared", "unlike {method}"),
            [("pool", "method"), ("pool", "tau_squared"), ("pool", "method")],
        ),
        (
            lambda c: (refer(c, "effect_sizes", "self", "effect_sizes"), choices(c, "effect_sizes", "measure", "as {self.measure} reads")),
            [("effect_sizes", "measure"), ("effect_sizes", "measure")],
        ),
        (
            lambda c: (
                choices(c, "heterogeneity", "pool", "of {pool.method}"),
                choices(c, "pool", "tau_squared", "as in {effect_sizes.measure}"),
                refer(c, "effect_sizes", "back", "heterogeneity"),
                choices(c, "effect_sizes", "measure", "the measure {back.pool}"),
            ),
            [("heterogeneity", "pool"), ("pool", "method"), ("pool", "tau_squared"), ("effect_sizes", "measure"), ("heterogeneity", "pool")],
        ),
        (
            lambda c: (
                choices(c, "heterogeneity", "pool", "of {pool.effect_sizes.measure}"),
                refer(c, "effect_sizes", "back", "heterogeneity"),
                choices(c, "effect_sizes", "measure", "the measure {back.pool}"),
            ),
            [("heterogeneity", "pool"), ("effect_sizes", "measure"), ("heterogeneity", "pool")],
        ),
    ],
    ids=["a choice reads its own parameter", "through another choice", "along refers to itself", "along refers through other calls", "two steps along refers"],
)
def test_a_seeded_brace_loop_is_found(edit, loop):
    assert loop in brace_loops(seeded(edit))


@pytest.mark.parametrize(
    ("reads", "message"),
    [
        ("by {weights}", "names no parameter weights of pool"),
        ("by {method.x}", "steps along method, which refers to no call"),
        ("by {effect_sizes.x}", "names no parameter x of effect_sizes"),
        ("by {method", "unbalanced brace"),
    ],
    ids=["an unknown parameter", "a step along no refers", "an unknown parameter of the referred call", "an unclosed brace"],
)
def test_a_brace_naming_no_parameter_fails(reads, message):
    with pytest.raises(AssertionError, match=re.escape(message)):
        brace_loops(seeded(lambda c: choices(c, "pool", "tau_squared", reads)))


def test_a_brace_along_refers_to_no_call_fails():
    edit = lambda c: (refer(c, "pool", "elsewhere", "meta_regression"), choices(c, "pool", "tau_squared", "by {elsewhere.x}"))
    with pytest.raises(AssertionError, match=re.escape("steps along elsewhere, which refers to meta_regression, no call of the registry")):
        brace_loops(seeded(edit))


def test_registry_says_what_each_parameter_takes():
    got = {item["call"]: item for item in plan.registry()["items"]}
    assert list(got) == list(plan.CALLS)
    assert got["effect_sizes"] == {
        "call": "effect_sizes",
        "reads": plan.READS["effect_sizes"],
        "params": [
            {"name": "input", "required": True, "pattern": plan.INPUT_FILE.pattern},
            {
                "name": "measure",
                "required": True,
                "choices": [{"value": "odds_ratio", "reads": "odds ratio"}, {"value": "risk_ratio", "reads": "risk ratio"}],
            },
        ],
    }
    assert got["pool"]["params"][0] == {"name": "effect_sizes", "required": True, "refers": "effect_sizes"}
    assert got["pool"]["params"][1]["defaultValue"] == "random_effects"
    assert [c["value"] for c in got["pool"]["params"][1]["choices"]] == ["fixed_effect", "random_effects"]
    assert got["not_poolable"]["params"][2] == {"name": "row", "unsetReads": "every study"}


def test_registry_values_have_their_fields_json_types():
    for item in json.loads(json.dumps(plan.registry()))["items"]:
        assert isinstance(item["call"], str)
        assert isinstance(item["reads"], str)
        for p in item["params"]:
            assert p.get("required", True) is True, p
            for key in ("defaultValue", "pattern", "refers", "unsetReads"):
                assert isinstance(p.get(key, ""), str), (item["call"], p)
            for c in p.get("choices", []):
                assert set(c) == {"value", "reads"} and all(isinstance(v, str) and v for v in c.values()), p


def test_a_parameter_has_unset_words_when_optional_with_no_default():
    for item in plan.registry()["items"]:
        for p in item["params"]:
            optional_bare = not p.get("required") and not p.get("defaultValue")
            assert bool(p.get("unsetReads")) == optional_bare, (item["call"], p)
            assert not BRACE.search(p.get("unsetReads", "")), (item["call"], p)
            assert sum(bool(p.get(k)) for k in ("pattern", "refers", "choices")) <= 1, (item["call"], p)


def test_registry_is_the_calls_both_runners_hold():
    assert CALLS.read_text() == json.dumps(plan.registry(), indent=2) + "\n"
