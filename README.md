# workers-stats

The statistics side of MetaCensus's agent workers: the images in which an agent runs its analysis offline, the code that runs there, and the worker that runs the agent.

## Images

Two sandbox images, built from [`sandbox/Dockerfile`](sandbox/Dockerfile), one target each:

| Image | Holds |
|---|---|
| `sandbox-stats-python` | CPython 3.12 with the stats library and `stats-run`, numpy, scipy, pandas, statsmodels and matplotlib |
| `sandbox-stats-r` | R with `metafor`, `jsonlite` and their dependencies, and R's `stats-run` |

Each is `FROM ${BASE}`, [metacensus/library-agents](https://github.com/metacensus/library-agents)' `sandbox-base`, pinned by digest, with `git`, which checks a research project's work trees out, and no `gh`; each image runs as uid and gid 65532.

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

And it registers `stats.v1.ListCalls`, which takes no input, runs no activity, and returns [`calls.json`](stats/fixtures/calls.json) as the worker embeds it, the bytes the sandboxes read: each call with its `reads`, one sentence whose braces a step's values fill, and its `params`, each value a parameter chooses from with the words its brace reads, as library-api's `AnalysisCall` defines them. The bytes' sha256 is the list's version.

The agent's model is Anthropic's, as `MODEL_PROVIDERS=anthropic` with its key in `MODEL_PROVIDER_ANTHROPIC_KEY_FILE`. Beside [the library's environment](https://github.com/metacensus/library-agents/blob/v0.3.0-rc.21/README.md#transcripts), which holds the `TRANSCRIPT_*` variables, each worker requires `TEMPORAL_ADDRESS`, `TEMPORAL_NAMESPACE`, `TEMPORAL_TASK_QUEUE` and `HEALTH_CHECK_ADDRESS`, naming each one unset at its start, and reads `METACENSUS_API_URL` and `METACENSUS_API_TOKEN_FILE`, a bearer token read again on each call, and `STATS_STORE_BUCKET` and `AWS_REGION`: the URL of the S3-compatible bucket it stages files in, path-style or virtual-hosted, and its region. It holds the store's credential, from the AWS SDK's default chain, writing each file through a URL it presigns and serving `sandbox.v1.Grant` on its queue, which mints the read URLs a sandbox fetches by; both it and each sandbox's sidecar reach the bucket at that URL. The rows are the arm rows, in the selection's run's results, of each study whose paper the spec neither excludes nor drops for an overlap, read through `ListResults` and `GetResult`; `stats-run` pools from counts, so a selection that sets none posts the Analysis `Failed`. So does a spec whose parts disagree, as [`agree.go`](internal/analysis/agree.go) checks; so does an arm row that an `In` clause keeps only by a value it lacks.

A `TRANSCRIPT_REGION` left unset needs `s3:GetBucketLocation` unless the endpoint names the region.

The workers run on library-agents v0.3.0-rc.21. Each agent definition names its job: `analyze` for `AnalyzeTopicPython` and `AnalyzeTopicR`, `answer-spec` for `AnswerSpecPython` and `AnswerSpecR`, and `answer-run` for `AnswerRun`. The operant worker reads `MODEL_CONFIG` once, at its start: unset, it pins its definitions to provider `anthropic` and model `claude-opus-5-5`; set, it pins none, and the config [the library](https://github.com/metacensus/library-agents/blob/v0.3.0-rc.21/README.md#the-file-model-config) reads chooses each run's model for its job, once, at the run's start, and records the choice, so a run replays as it was recorded whichever a worker decided. `MODEL_CONFIG=file` reads the YAML `MODEL_CONFIG_FILE` names, each job's routes on providers `MODEL_PROVIDERS` lists:

```yaml
jobs:
  analyze:
    flex: pinned
    order:
      - {provider: anthropic, model: claude-haiku-5-5}
  answer-spec:
    flex: pinned
    order:
      - {provider: anthropic, model: claude-haiku-5-5}
```

A job the config routes nowhere fails its run before it asks for a sandbox: the Analysis posts `Failed` as a fault no change to the spec fixes, and a spec's session notes its answerer's end. `AnswerRun` stays pinned whatever the run-chat worker's config, since each removal it proposes names its model as producer and no hook reads the model a config chose. No definition sets `Close` or `Idle`. Once the operant worker has run with `MODEL_CONFIG` set, it rolls back no further than v0.3.0-rc.18, the first release carrying `model-choice-v1`: a run's brief records its job and schedules `ChooseModel`, which an older worker neither replays nor decodes, `State.model_choice` among them. Once any of their Operants has started on rc.21, the operant and run-chat workers roll back no further than v0.3.0-rc.21, the first release carrying `budget-v1` at version 4, `sub-terminated` and `budget-crossing`, which an older worker does not replay; a run on rc.21 records `deliver-v1` beside rc.12's `ledger-v1` too, which a worker older than v0.3.0-rc.13 does not replay, as [the library's operant spec](https://github.com/metacensus/library-agents/blob/v0.3.0-rc.21/spec/operant/v1/operant.md#conventions) holds; once any of their Operants has received a `Close` or been revived, as `operant close` and `operant revive` do, no further than v0.3.0-rc.14, the first carrying `close-v1`, `closing-v1` and `revive-v1`.

[`PrepareCorpus`](internal/analysis/corpus.go) prepares a sandbox from a research project: its input a `stats.v1.ProjectCorpus` ([`corpus.proto`](proto/stats/v1/corpus.proto)), each repository, the project and its submodule, one git bundle in the store, and each LFS file its own object. It has the sandbox fetch every object the phase holds at once, each by a short-lived URL, so only the URL, path, digest and size reach history; clones each bundle into its work tree under `/workspace`, the outer first; and places each LFS file over its pointer. A phase 0 sandbox holds no `data/processed/`. No workflow the workers register calls it yet: `PrepareProject`, an Operant whose Prepare it is, is registered only by the replay test and `make test-integration`.

## The stager

[`cmd/stager`](cmd/stager) reads a research project's repositories and stages them for `PrepareCorpus`: each repository, the project and every submodule its tree records, as one `git bundle` object, each LFS file, fetched through the repository's LFS batch API, as its own object, and the `ProjectCorpus` listing them, each with its sha256 and size, printed and written beside them as `corpus.json`. A submodule's bundle has its `HEAD` at the commit its parent's tree records. Every object is written under `-prefix` and nowhere else, through the write URLs of the store `STATS_STORE_BUCKET` and `AWS_REGION` name. The read credential is the file `STAGER_TOKEN_FILE` or `-token-file` names, sent as basic auth over https to the origin of the project's own repository, where GitHub serves both git and LFS, and to no other host; a submodule's URL must be https, and one on another host is read without it; it is never logged. A repository the stager reads is held whole in memory, so an object is bounded by it and by S3's single-write limit. It is a command and not an activity: a project is staged once, by a person or a job, before any workflow names it.

## The run-chat worker

[`cmd/workers/run-chat`](cmd/workers/run-chat) is a second operant worker, built into the same image as `/bin/run-chat` and run by its own Deployment on queue `run-chat`, through `TEMPORAL_TASK_QUEUE`. It registers only a member's agent session on a run ([`internal/runchat`](internal/runchat)), `ConverseRun`, which the API signal-with-starts as `run-chat/<topicId>/<runId>/<userId>` on each of that member's messages there: its input a `RunChatMessageListRequest` naming the run and member, `after` 0, and its signal `message` the same with `after` the seq before the new message. The session hands each new member message, headed with its seq and followed by the cell it asks about, to one Operant, `AnswerRun`, in a `stats-python` sandbox; a message signalled again, as the API re-signals one left without a reply, is handed on once. Prepare stages, through the reads `run_chat.proto` allows the agent, the run, a summary of its results and each result, its latest approved version and the member's conversation, the newest messages that fit in a file; a result too large to stage whole is staged as its first rows that fit, and each file is staged again on a warm wake. After posts the reply through `ReplyRunChatMessage`, its `inReplyTo` the newest member message it answers: a reply with no text or no cites, and one the route refuses as invalid, is feedback to the agent. A proposal is the run's approved version less the papers the agent suggests removing, on its latest revision, restating every removal held as it is held; each new removal names the agent's model as its producer, for the member, who applies or leaves it. Failures, continue-as-new and the idle end are the spec session's, as above. The run-chat worker reads the same environment as the operant worker, less `STATS_STORE_BUCKET` and `AWS_REGION`.

## Commands

`make` lists the targets. `make check` is the gate, and needs Docker, uv and Go; `make build test-image KIND=python|r|operant` builds an image and checks it with `--network none`: a sandbox's toolchain and the fixture plan through its `stats-run`, or each worker's refusal to start unconfigured. `make proto` regenerates [`gen/`](gen) from [`proto/`](proto), with buf and protoc-gen-go from [`tools/proto`](tools/proto). `make test-integration` runs `PrepareProject` over an invented project in a `stats-python` sandbox through library-agents' e2e harness, at the version `go.mod` pins, with its images built from the module cache; it needs Docker.

## License

AGPL-3.0, in [`LICENSE`](LICENSE).
