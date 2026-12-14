# workers-stats

The statistics side of MetaCensus's agent workers: the images in which an agent runs its analysis offline, and the code that runs there.

## Images

Two sandbox images, built from [`sandbox/Dockerfile`](sandbox/Dockerfile), one target each:

| Image | Holds |
|---|---|
| `sandbox-stats-python` | CPython 3.12 with numpy, scipy, pandas, statsmodels and matplotlib |
| `sandbox-stats-r` | R with `metafor` and its dependencies |

Each is `FROM ${BASE}`, the sandbox base of [metacensus/library-agents](https://github.com/metacensus/library-agents): its shell, GNU tools, `python3`, `curl`, `jq`, `make`, archivers and the `sandbox` user (uid and gid 65532), with no `git` or `gh`. Until the library publishes that image, `BASE` defaults to the Dockerfile's `base` stage, an Alpine image with the same contents.

Every package is installed at build time from pinned artifacts, so a sandbox with no network has all it needs. Python packages are hashed wheels from [`sandbox/python/requirements.txt`](sandbox/python/requirements.txt); statsmodels and matplotlib publish no musllinux aarch64 wheel, so their hashed sdists compile in a build stage that the image does not keep. R's packages come from a dated CRAN snapshot (`CRAN` in the Dockerfile).

## Commands

`make` lists the targets. `make check` is the gate; `make build test-image KIND=python|r` builds an image and runs its toolchain with `--network none`. Docker is the only tool needed.

## CI

A pull request runs `make check` and builds and tests both images on native `linux/arm64` runners. A push to `main` pushes each image to its ECR repository (`metacensus/sandbox-stats-python` and `metacensus/sandbox-stats-r`) through its own role, tests the pushed digest, then tags `sha-<7>`, and `main` while the commit is `main`'s head. A `v*` tag adds the version tag to that commit's tested `sha-` image.

## License

AGPL-3.0, in [`LICENSE`](LICENSE).
