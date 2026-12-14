# workers-stats

The statistics side of MetaCensus's agent workers: the images in which an agent runs its analysis offline, the code that runs there, and the worker that runs the agent.

## Images

Two sandbox images, built from [`sandbox/Dockerfile`](sandbox/Dockerfile), one target each:

| Image | Holds |
|---|---|
| `sandbox-stats-python` | CPython 3.12 with the stats library and `stats-run`, numpy, scipy, pandas, statsmodels and matplotlib |
| `sandbox-stats-r` | R with `metafor` and its dependencies |

Each is `FROM ${BASE}`, the sandbox base of [metacensus/library-agents](https://github.com/metacensus/library-agents): uid and gid 65532, no `git` or `gh`. Until it publishes, `BASE` defaults to the Dockerfile's `base` stage.

Every package is installed at build time from pinned artifacts, so a sandbox with no network has all it needs. Python packages are hashed wheels from [`stats/uv.lock`](stats/uv.lock), the library's dependencies and its `sandbox` group; statsmodels and matplotlib publish no musllinux aarch64 wheel, so their hashed sdists compile in a build stage that the image does not keep. R's packages come from a dated CRAN snapshot (`CRAN` in the Dockerfile).

## The stats library

[`stats/`](stats) is the library a plan calls and `stats-run`, which runs one: each call and its parameters are in [`plan.py`](stats/src/stats/plan.py), what a run reads and records in [`run.py`](stats/src/stats/run.py). The same plan and inputs give the same `results.json`, byte for byte.

## The operant worker

[`cmd/workers/operant`](cmd/workers/operant) is the operant worker of [metacensus/library-agents](https://github.com/metacensus/library-agents), its image `worker-agents-stats-operant`. It registers `AnalyzeTopicPython` ([`internal/analysis`](internal/analysis)): an Operant whose agent, in a `stats-python` sandbox, writes the findings of a confirmed analysis spec's plan as `stats-run` recorded them, and whose gates run the plan again to the same bytes and check the staged rows and plan. Its Charter is an `AnalysisGetRequest`, and its output the `AnalysisUpdateRequest` it posts, both from [metacensus/library-api](https://github.com/metacensus/library-api)'s `analysis.proto`. Its activities, on the worker's own queue, read the analysis, its spec revision and the rows, and post the Analysis. On each new sandbox, Prepare puts the plan, the rows and their checksums in through the sandbox's handle and runs the plan; a plan or rows it cannot use, or a plan `stats-run` refuses, posts the Analysis `Failed`. Once the gates pass, After reads the plan, rows and results back, holds the plan and rows to the API's, checks every reference the findings carry, and posts the Analysis `Complete` with its receipt; a refusal is feedback to the agent.

The agent's model is Anthropic's, as `MODEL_PROVIDERS=anthropic` with its key in `MODEL_PROVIDER_ANTHROPIC_KEY_FILE`. Beside the library's environment, the worker reads `METACENSUS_API_URL` and `METACENSUS_API_TOKEN_FILE`, a bearer token read again on each call. The API serves no route for a run's rows yet, so reading them refuses.

## Commands

`make` lists the targets. `make check` is the gate, and needs Docker, uv and Go; `make build test-image KIND=python|r|operant` builds an image and checks it with `--network none`: a sandbox's toolchain, and for Python the fixture plan through `stats-run`, or the worker's refusal to start unconfigured.

## License

AGPL-3.0, in [`LICENSE`](LICENSE).
