# workers-stats

The statistics side of MetaCensus's agent workers: the images in which an agent runs its analysis offline, the code that runs there, and the worker that runs the agent.

## Images

Two sandbox images, built from [`sandbox/Dockerfile`](sandbox/Dockerfile), one target each:

| Image | Holds |
|---|---|
| `sandbox-stats-python` | CPython 3.12 with the stats library and `stats-run`, numpy, scipy, pandas, statsmodels and matplotlib |
| `sandbox-stats-r` | R with `metafor` and its dependencies |

Each is `FROM ${BASE}`, [metacensus/library-agents](https://github.com/metacensus/library-agents)' `sandbox-base`, pinned by digest, with no `git` or `gh`; each image runs as uid and gid 65532.

Every package is installed at build time from pinned artifacts, so a sandbox with no network has all it needs. Python packages are hashed wheels from [`stats/uv.lock`](stats/uv.lock), the library's dependencies and its `sandbox` group; statsmodels and matplotlib publish no musllinux aarch64 wheel, so their hashed sdists compile in a build stage that the image does not keep. R's packages come from a dated CRAN snapshot (`CRAN` in the Dockerfile). The build tools of those sdists and of the stats package, `uv_build` included, are pinned by hash in [`build-constraints.txt`](sandbox/python/build-constraints.txt).

## Supply chain

Every build input is pinned as far as it can be rebuilt: the base image and the Go and Alpine images by digest, the Python packages and their build tools by hash, the R packages to the dated snapshot, and every action to a commit SHA. The Alpine packages (uv, R, the compilers and libraries) are pinned to the Alpine release their base carries and not to package versions: Alpine's mirror keeps only a release's latest build of a package, so a version pin fails the build whenever the mirror moves on, and an image that cannot be rebuilt cannot take a security fix. The weekly rebuild of `main`'s head takes the current packages instead, and the nightly image scan fails on a HIGH or CRITICAL finding that has a fix.

- **Secrets.** CI scans the full git history with gitleaks on every pull request (`make secrets`).
- **Images.** [`image-scan.yml`](.github/workflows/image-scan.yml) scans the three published `main` images nightly. `main.yml` rebuilds `main`'s head weekly with no cache, tests it and moves `main` alone; each commit's `sha-` image stays what its own run tested.

## The stats library

[`stats/`](stats) is the library a plan calls and `stats-run`, which runs one: each call and its parameters are in [`plan.py`](stats/src/stats/plan.py), what a run reads and records in [`run.py`](stats/src/stats/run.py). The same plan and inputs give the same `results.json`, byte for byte.

## The operant worker

[`cmd/workers/operant`](cmd/workers/operant) is the operant worker of [metacensus/library-agents](https://github.com/metacensus/library-agents), its image `worker-agents-stats-operant`. It registers `AnalyzeTopicPython` ([`internal/analysis`](internal/analysis)): an Operant whose agent, in a `stats-python` sandbox, writes the findings of a confirmed analysis spec's plan as `stats-run` recorded them, and whose gates run the plan again to the same bytes and check the staged rows and plan. Its Charter is an `AnalysisGetRequest`, and its output the `AnalysisUpdateRequest` it posts, both from [metacensus/library-api](https://github.com/metacensus/library-api)'s `analysis.proto`. Its activities, on the worker's own queue, read the analysis, its spec revision and the rows, and post the Analysis. On each new sandbox, Prepare puts the plan, the rows and their checksums in through the sandbox's handle and runs the plan; a plan or rows it cannot use, or a plan `stats-run` refuses, posts the Analysis `Failed`. Once the gates pass, After reads the plan, rows and results back, holds the plan and rows to the API's, checks every reference the findings carry, and posts the Analysis `Complete` with its receipt; a refusal is feedback to the agent.

It also registers a spec's agent session, `ConverseSpecPython` and `ConverseSpecR`, which the API signal-with-starts as `analysis-session/<analysisSpecId>` on each member message: its input an `AnalysisMessageListRequest` naming the spec, its signal `message` the same with `after`, exclusive, the seq before the new messages. The session lists the messages after `after`, and hands each new member message to one long-lived Operant, `AnswerSpecPython` or `AnswerSpecR` in a `stats-python` or `stats-r` sandbox, through its `Message` signal. Prepare stages the spec's latest revision and the newest messages of the conversation that fit in a file; After reads the artifacts the agent names and posts its reply through `ReplyAnalysisMessage`, retried only on a failure that proves nothing was written, and the sandbox is released. The next message relets a sandbox and runs Prepare again. An answerer that ends is noted in the conversation, and the next message starts another. After 100 signals the session continues as new once the answerer has replied, or after 30 minutes without a reply, noting the answer it cancels; the next run first answers any member message that arrived meanwhile.

The agent's model is Anthropic's, as `MODEL_PROVIDERS=anthropic` with its key in `MODEL_PROVIDER_ANTHROPIC_KEY_FILE`. Beside the library's environment, the worker reads `METACENSUS_API_URL` and `METACENSUS_API_TOKEN_FILE`, a bearer token read again on each call. The rows are each study's arm rows in the selection's run's results, read through `ListResults` and `GetResult`; `stats-run` pools from counts, so a selection that sets none posts the Analysis `Failed`.

## Commands

`make` lists the targets. `make check` is the gate, and needs Docker, uv and Go; `make build test-image KIND=python|r|operant` builds an image and checks it with `--network none`: a sandbox's toolchain, and for Python the fixture plan through `stats-run`, or the worker's refusal to start unconfigured.

## License

AGPL-3.0, in [`LICENSE`](LICENSE).
