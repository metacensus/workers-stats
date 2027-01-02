# Both sandbox images, one target each, on library-agents' sandbox-base. Each
# runs as uid 65532 on a read-only root with /tmp and /workspace mounted, so
# HOME and the caches are under /tmp. Each holds git, which checks a research
# project's work trees out of its bundles.
ARG BASE=docker.io/metacensus/sandbox-base:v0.3.0-rc.23@sha256:fcc7bcf4a55c2e86a173b895c716ebb80d47d9f5e45dc39e630aa36d446c771c

# CPython and the stats stack are built into /opt, then copied whole, so the
# image holds no compiler, uv or package cache.
FROM ${BASE} AS python-build
USER root
RUN apk add --no-cache uv build-base freetype-dev libpng-dev
ENV UV_PYTHON_INSTALL_DIR=/opt/python UV_PYTHON_DOWNLOADS=manual UV_LINK_MODE=copy
RUN uv python install 3.12.13
COPY sandbox/python/build-constraints.txt /tmp/
COPY stats /src/stats
RUN uv export --project /src/stats --frozen --no-dev --group sandbox --no-emit-project -o /tmp/requirements.txt \
 && uv venv --python 3.12.13 /opt/venv \
 && UV_BUILD_CONSTRAINT=/tmp/build-constraints.txt uv pip install --python /opt/venv/bin/python \
      --compile-bytecode \
      --require-hashes --only-binary :all: --no-binary statsmodels,matplotlib -r /tmp/requirements.txt \
 && UV_BUILD_CONSTRAINT=/tmp/build-constraints.txt uv pip install --python /opt/venv/bin/python --compile-bytecode --no-deps /src/stats
# The venv is built by uv; nothing at runtime needs pip. The check runs the
# base interpreter, which is the one that carried pip.
RUN rm -rf /opt/python/cpython-*/bin/pip* \
      /opt/python/cpython-*/lib/python3*/site-packages/pip* \
      /opt/python/cpython-*/lib/python3*/ensurepip \
 && "$(readlink -f /opt/venv/bin/python)" -I -c "import importlib.util as u; assert not any(u.find_spec(m) for m in ('pip', 'ensurepip'))"

FROM ${BASE} AS python
USER root
RUN apk add --no-cache freetype libpng libstdc++ git
COPY --from=python-build /opt/python /opt/python
COPY --from=python-build /opt/venv /opt/venv
ENV PATH=/opt/venv/bin:$PATH MPLBACKEND=Agg MPLCONFIGDIR=/tmp/matplotlib HOME=/tmp XDG_CACHE_HOME=/tmp/.cache
WORKDIR /workspace
USER 65532:65532

# R from Alpine, and metafor and jsonlite from a dated CRAN snapshot; the
# compilers they need are removed once they are built.
FROM ${BASE} AS r
USER root
ARG CRAN=https://packagemanager.posit.co/cran/2026-12-01
RUN apk add --no-cache R R-mathlib libgfortran libstdc++ git \
 && apk add --no-cache --virtual .build R-dev build-base gfortran \
 && Rscript -e "install.packages(c('metafor', 'jsonlite'), repos = '$CRAN', Ncpus = 4); library(metafor); library(jsonlite)" \
 && apk del .build
COPY stats-r/*.R stats/fixtures/calls.json /opt/stats-r/
COPY --chmod=755 stats-r/stats-run /usr/local/bin/stats-run
ENV HOME=/tmp XDG_CACHE_HOME=/tmp/.cache
WORKDIR /workspace
USER 65532:65532
