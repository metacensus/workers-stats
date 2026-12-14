# workers-stats

The statistics side of MetaCensus's agent workers: the images in which an agent runs its analysis offline, and the code that runs there.

## Images

Two sandbox images, built from [`sandbox/Dockerfile`](sandbox/Dockerfile), one target each:

| Image | Holds |
|---|---|
| `sandbox-stats-python` | CPython 3.12 with the stats library and `stats-run`, numpy, scipy, pandas, statsmodels and matplotlib |
| `sandbox-stats-r` | R with `metafor` and its dependencies |

Each is `FROM ${BASE}`, the sandbox base of [metacensus/library-agents](https://github.com/metacensus/library-agents): uid and gid 65532, no `git` or `gh`. Until it publishes, `BASE` defaults to the Dockerfile's `base` stage.

Every package is installed at build time from pinned artifacts, so a sandbox with no network has all it needs. Python packages are hashed wheels from [`stats/uv.lock`](stats/uv.lock), the library's dependencies and its `sandbox` group; statsmodels and matplotlib publish no musllinux aarch64 wheel, so their hashed sdists compile in a build stage that the image does not keep. R's packages come from a dated CRAN snapshot (`CRAN` in the Dockerfile).

## The stats library

[`stats/`](stats) is the library a plan calls and `stats-run <plan.json> <inputs-dir> <out-dir>`, which runs one: each call and its parameters are in [`plan.py`](stats/src/stats/plan.py), what a run reads and records in [`run.py`](stats/src/stats/run.py). The same plan and inputs give the same `results.json`, byte for byte.

## Commands

`make` lists the targets. `make check` is the gate, and needs Docker and uv; `make build test-image KIND=python|r` builds an image and runs its toolchain with `--network none`, and for Python the fixture plan through `stats-run`.

## License

AGPL-3.0, in [`LICENSE`](LICENSE).
