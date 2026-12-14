# Working in this repo

This repository is public: nothing committed, and no issue, PR or comment, names a private repository, its issues or its contents.

Work lands through a branch and a pull request, with CI green before it merges. See the [README](README.md) for what the repository is.

## Layout

- `sandbox/Dockerfile` builds both images, a target each (`python`, `r`), and holds the stand-in `base` stage.
- `stats/` is the stats library and `stats-run`; its `uv.lock` is the Python image's one source of packages.
- `sandbox/python/build-constraints.txt` pins the tools that build statsmodels' and matplotlib's sdists.
- `cmd/workers/operant` is the operant worker and its Dockerfile; `internal/analysis` is `AnalyzeTopicPython`, its staging, checks and activities; `internal/api` calls library-api's routes by name.
- `scripts/test-image.sh` is `make test-image`.
- `.github/workflows/` holds `ci.yml` (pull requests), `main.yml` (publish on push to `main`), `release.yml` (version tags) and `actions-audit.yml`; every action is pinned to a commit SHA.

## The gate

`make check` is what CI's check job runs; `make build test-image KIND=python|r|operant` is its image job, which `main.yml` repeats over the pushed digest. Run all three before a push.
