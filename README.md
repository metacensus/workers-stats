# workers-stats

The statistics side of MetaCensus's agent workers: the images in which an agent runs its analysis offline, the code that runs there, and the worker that runs the agent.

## Images

Two sandbox images, built from [`sandbox/Dockerfile`](sandbox/Dockerfile), one target each:

| Image | Holds |
|---|---|
| `sandbox-stats-python` | CPython 3.12 with the stats library and `stats-run`, numpy, scipy, pandas, statsmodels and matplotlib |
| `sandbox-stats-r` | R with `metafor`, `jsonlite` and their dependencies, and R's `stats-run` |

Each is `FROM ${BASE}`, [metacensus/library-agents](https://github.com/metacensus/library-agents)' `sandbox-base`, pinned by digest, with no `git` or `gh`; each image runs as uid and gid 65532.

Every package is installed at build time from pinned artifacts, so a sandbox with no network has all it needs. Python packages are hashed wheels from [`stats/uv.lock`](stats/uv.lock), the library's dependencies and its `sandbox` group; statsmodels and matplotlib publish no musllinux aarch64 wheel, so their hashed sdists compile in a build stage that the image does not keep. R's packages come from a dated CRAN snapshot (`CRAN` in the Dockerfile).

## Supply chain

The Alpine packages (uv, R and the compilers and libraries) are pinned to the Alpine release their base carries, not to package versions: Alpine's mirror keeps only a release's latest build of a package, so a version pin fails the build once the mirror moves on. R's packages are pinned to the dated CRAN snapshot, whose URL serves the same files for good; no checksum of what it served is recorded.

The nightly scan of the published `:main` images and the weekly no-cache rebuild of `main`'s head keep `:main` current and scanned. A fix reaches what runs only through a new commit's `sha-` image and a bump of the version that deployment pins.

## The stats library

[`stats/`](stats) is the library a plan calls and `stats-run`, which runs one: each call and its parameters are in [`plan.py`](stats/src/stats/plan.py), what a run reads and records in [`run.py`](stats/src/stats/run.py). The same plan and inputs give the same `results.json`, byte for byte.

[`stats-r/`](stats-r) is `stats-run` in R, invoked the same way: it takes the calls in [`calls.json`](stats/fixtures/calls.json), which the library's `stats-run --calls` prints, computes with metafor's `escalc` and `rma.uni`, and records the same refs to the same digits, its `library` `metafor-<version>`; near τ² = 0 metafor halves its REML step where the library clips τ² to 0, so values can differ there by about the stopping tolerance.

## The operant worker

[`cmd/workers/operant`](cmd/workers/operant) is the operant worker of [metacensus/library-agents](https://github.com/metacensus/library-agents), its image `worker-agents-stats-operant`. It registers `AnalyzeTopicPython` and `AnalyzeTopicR` ([`internal/analysis`](internal/analysis)): an Operant per sandbox whose agent, in its `stats-python` or `stats-r` sandbox, writes the findings of a confirmed analysis spec's plan as `stats-run` recorded them, and whose gates run the plan again to the same bytes and check the staged rows and plan. Its Charter is an `AnalysisGetRequest`, and its output the `AnalysisUpdateRequest` it posts, both from [metacensus/library-api](https://github.com/metacensus/library-api)'s `analysis.proto`. Its activities, on the worker's own queue, read the analysis, its spec revision and the rows, stage files in the store, and post the Analysis. On each new sandbox, Prepare stages the plan, the rows and their checksums in the store, has the sandbox fetch each by a short-lived URL, so no row's bytes reach the workflow's history, and runs the plan; a plan or rows it cannot use, or a plan `stats-run` refuses, posts the Analysis `Failed` with what to change. A fault no change to the spec fixes, such as a sandbox the library denies as not sealed, posts it `Failed` saying so, and the worker's log holds the detail, without what `stats-run` quotes. Once the gates pass, After holds the plan and rows in the sandbox to the API's by their sha256, reads the results back, checks every reference the findings carry, and posts the Analysis `Complete` with its receipt; a refusal is feedback to the agent.

It also registers a spec's agent session, `ConverseSpecPython` and `ConverseSpecR`, which the API signal-with-starts as `analysis-session/<analysisSpecId>` on each member message: its input an `AnalysisChatMessageListRequest` naming the spec, its signal `message` the same with `after`, exclusive, the seq before the new messages. The session lists the messages after `after`, and hands each new member message to one Operant, `AnswerSpecPython` or `AnswerSpecR` in a `stats-python` or `stats-r` sandbox, through its `Message` signal, headed with its seq. Prepare stages the spec's latest revision and the newest messages of the conversation that fit in a file, through the store; After reads the artifacts the agent names and posts its reply through `ReplyAnalysisChatMessage`, its `inReplyTo` the newest member message it answers, and the sandbox is released. The key makes a reply that landed answer 409 `already_exists`, so the post retries any failure but a refusal and lands once. The next message relets a sandbox and runs Prepare again. An answerer that ends is noted in the conversation as the answer to the newest message it was handed, unless that message has one, and the next message starts another. After 100 signals the session continues as new once the answerer has replied, or after 30 minutes without a reply, noting the answer it cancels; the next run first answers any member message that arrived meanwhile. A session left idle completes and cancels its answerer, and the next message starts both again, the conversation carried in the transcript and the agent's model context not.

And it registers `stats.v1.ListCalls`, which takes no input, runs no activity, and returns [`calls.json`](stats/fixtures/calls.json) as the worker embeds it, the bytes the sandboxes read: each call with its `reads`, one sentence whose braces name the call's parameters, and its `params`. The bytes' sha256 is the list's version.

The agent's model is Anthropic's, as `MODEL_PROVIDERS=anthropic` with its key in `MODEL_PROVIDER_ANTHROPIC_KEY_FILE`. Beside the library's environment, the worker reads `METACENSUS_API_URL` and `METACENSUS_API_TOKEN_FILE`, a bearer token read again on each call, and `STATS_STORE_BUCKET` and `AWS_REGION`: the URL of the S3-compatible bucket it stages files in, path-style or virtual-hosted, and its region. It holds the store's credential, from the AWS SDK's default chain, writing each file through a URL it presigns and serving `sandbox.v1.Grant` on its queue, which mints the read URLs a sandbox fetches by; both it and each sandbox's sidecar reach the bucket at that URL. The rows are the arm rows, in the selection's run's results, of each study whose paper the spec neither excludes nor drops for an overlap, read through `ListResults` and `GetResult`; `stats-run` pools from counts, so a selection that sets none posts the Analysis `Failed`. So does a spec whose parts disagree, as [`agree.go`](internal/analysis/agree.go) checks; so does an arm row that an `In` clause keeps only by a value it lacks, and a study whose two arms have different parents.

The worker keeps each agent's conversation as a transcript in an S3-compatible bucket, as the library's operant worker does, from `TRANSCRIPT_ENDPOINT`, a scheme and host such as `https://s3.us-east-1.amazonaws.com`, `TRANSCRIPT_BUCKET`, and `TRANSCRIPT_REGION`, the bucket's region, which a deployment sets so the store need not look it up. It needs list, get and put on that bucket, under a credential from the ambient chain: `AWS_*` then `MINIO_*` variables, then IAM. It refuses to start where it cannot list the bucket.

## The run-chat worker

[`cmd/workers/run-chat`](cmd/workers/run-chat) is a second operant worker, built into the same image as `/bin/run-chat` and run by its own Deployment on queue `run-chat`, through `TEMPORAL_TASK_QUEUE`. It registers only a member's agent session on a run ([`internal/runchat`](internal/runchat)), `ConverseRun`, which the API signal-with-starts as `run-chat/<topicId>/<runId>/<userId>` on each of that member's messages there: its input a `RunChatMessageListRequest` naming the run and member, `after` 0, and its signal `message` the same with `after` the seq before the new message. The session hands each new member message, headed with its seq and followed by the cell it asks about, to one Operant, `AnswerRun`, in a `stats-python` sandbox; a message signalled again, as the API re-signals one left without a reply, is handed on once. Prepare stages, through the reads `run_chat.proto` allows the agent, the run, a summary of its results and each result, its latest approved version and the member's conversation, the newest messages that fit in a file; a result too large to stage whole is staged as its first rows that fit, and each file is staged again on a warm wake. After posts the reply through `ReplyRunChatMessage`, its `inReplyTo` the newest member message it answers: a reply with no text or no cites, and one the route refuses as invalid, is feedback to the agent. A proposal is the run's approved version less the papers the agent suggests removing, on its latest revision, restating every removal held as it is held; each new removal names the agent's model as its producer, for the member, who applies or leaves it. Failures, continue-as-new and the idle end are the spec session's, as above. The run-chat worker reads the same environment as the operant worker, less `STATS_STORE_BUCKET` and `AWS_REGION`, and keeps its transcripts as the operant worker does, with the same rights on its `TRANSCRIPT_BUCKET`.

## Commands

`make` lists the targets. `make check` is the gate, and needs Docker, uv and Go; `make build test-image KIND=python|r|operant` builds an image and checks it with `--network none`: a sandbox's toolchain and the fixture plan through its `stats-run`, or each worker's refusal to start unconfigured.

## License

AGPL-3.0, in [`LICENSE`](LICENSE).
