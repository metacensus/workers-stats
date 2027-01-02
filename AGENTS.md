# Working in this repo

This repository is public: nothing committed, and no issue, PR or comment, names a private repository, its issues or its contents.

Work lands through a branch and a pull request, with CI green before it merges. See the [README](README.md) for what the repository is.

## Layout

- `sandbox/Dockerfile` builds both images, a target each (`python`, `r`), on library-agents' `sandbox-base`.
- `stats/` is the stats library and `stats-run`; its `uv.lock` is the Python image's one source of packages.
- `stats-r/` is R's `stats-run`, on metafor; its `tests/` run in `make test-image KIND=r`.
- `sandbox/python/build-constraints.txt` pins by hash the tools that build statsmodels' and matplotlib's sdists and the stats package.
- `cmd/workers/operant` is the operant worker, `internal/analysis` its workflows; `cmd/workers/run-chat` is the run-chat worker, `internal/runchat` its workflows. Their Dockerfile, under `cmd/workers/operant`, builds both into one image, with `/bin/stager` and the `git` it runs.
- `internal/providers` is the model provider both model-calling workers offer beside the library's: `chat-openrouter`, served only where `MODEL_PROVIDERS` lists it.
- `internal/record` is what each package's `TestRecord` shares.
- `cmd/stager` stages a research project in the stats store as the `ProjectCorpus` that `PrepareCorpus` reads; `internal/stager` is its code.
- `internal/project` is the invented research project the corpus tests stage.
- `proto/` is the workers' own messages, `gen/` the Go `make proto` generates from them.
- `e2e/` runs `PrepareProject` through library-agents' e2e harness, as `make test-integration`.
- `scripts/test-image.sh` is `make test-image`.
- `.github/workflows/` holds `ci.yml` (pull requests), `main.yml` (publish on push to `main`, and the weekly rebuild of its head; a pull request changing it or a Dockerfile runs its build and test alone), `release.yml` (version tags), `image-scan.yml` (nightly scan of the published images), `actions-audit.yml`, `gitleaks.yml`, `license-scan.yml`, `vulnerability-scan.yml` and `dependabot-merge.yml`; every action is pinned to a commit SHA. `.github/license-allow.txt` is the license-scan allow-list, and `osv-scanner.toml` overrides the license of a dependency whose own repository states one that the scan cannot read.

## The gate

`make check` is what CI's check job runs, `make secrets` the secrets scan that `gitleaks.yml` runs; `make build test-image KIND=python|r|operant` is its image job, which `main.yml` repeats over the archive it pushes, and `make build KIND=python e2e` is the python leg's end-to-end test. `make test-integration` prepares an invented project's sandbox through library-agents' e2e harness. Run them before a push.

A change that adds a `GetVersion` marker first records the histories of the paths the marker changes, before it edits the workflow, so they are what `main` writes: `TestRecord` in `internal/analysis` and in `internal/runchat` says how, and each package's `TestReplay` replays its histories under `make check`.
