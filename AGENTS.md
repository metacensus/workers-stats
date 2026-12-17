# Working in this repo

This repository is public: nothing committed, and no issue, PR or comment, names a private repository, its issues or its contents.

Work lands through a branch and a pull request, with CI green before it merges. See the [README](README.md) for what the repository is.

## Layout

- `sandbox/Dockerfile` builds both images, a target each (`python`, `r`), on library-agents' `sandbox-base`.
- `stats/` is the stats library and `stats-run`; its `uv.lock` is the Python image's one source of packages.
- `stats-r/` is R's `stats-run`, on metafor, held to the stats library's by `stats/fixtures` (the bcg plan's `results.json`, and `calls.json`, the calls both take); its `tests/` run in `make test-image KIND=r`.
- `sandbox/python/build-constraints.txt` pins by hash the tools that build statsmodels' and matplotlib's sdists and the stats package.
- `cmd/workers/operant` is the operant worker.
- `scripts/test-image.sh` is `make test-image`.
- `.github/workflows/` holds `ci.yml` (pull requests), `main.yml` (publish on push to `main`, and the weekly rebuild of its head), `release.yml` (version tags), `image-scan.yml` (nightly scan of the published images) and `actions-audit.yml`; every action is pinned to a commit SHA.

## The gate

`make check` is what CI's check job runs, `make secrets` its secrets job; `make build test-image KIND=python|r|operant` is its image job, which `main.yml` repeats over the pushed digest, and `make build KIND=python e2e` is the python leg's end-to-end test. Run them before a push.
