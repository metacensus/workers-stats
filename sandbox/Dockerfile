# Both sandbox images, one target each. BASE defaults to the stand-in stage below
# until the library's sandbox-base publishes.
ARG BASE=base

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS base
RUN apk add --no-cache bash \
      coreutils grep sed gawk findutils diffutils procps-ng lsof file xxd \
      perl python3 curl jq make tar gzip unzip \
 && addgroup -g 65532 sandbox \
 && adduser -D -u 65532 -G sandbox sandbox \
 && mkdir /workspace && chown 65532:65532 /workspace
# The root filesystem is read-only at run time: /tmp is what is writable.
ENV HOME=/tmp XDG_CACHE_HOME=/tmp/.cache
WORKDIR /workspace
USER 65532:65532

# CPython and the stats stack are built into /opt, then copied whole, so the
# image holds no compiler, uv or package cache.
FROM ${BASE} AS python-build
USER root
RUN apk add --no-cache uv build-base freetype-dev libpng-dev
ENV UV_PYTHON_INSTALL_DIR=/opt/python UV_PYTHON_DOWNLOADS=manual UV_LINK_MODE=copy
RUN uv python install 3.12.13
COPY sandbox/python/build-constraints.txt /tmp/
COPY stats /src/stats
# The stats library and the sandbox group, from stats/uv.lock.
RUN uv export --project /src/stats --frozen --no-dev --group sandbox --no-emit-project -o /tmp/requirements.txt \
 && uv venv --python 3.12.13 /opt/venv \
 && UV_BUILD_CONSTRAINT=/tmp/build-constraints.txt uv pip install --python /opt/venv/bin/python \
      --compile-bytecode \
      --require-hashes --only-binary :all: --no-binary statsmodels,matplotlib -r /tmp/requirements.txt \
 && uv pip install --python /opt/venv/bin/python --compile-bytecode --no-deps /src/stats

FROM ${BASE} AS python
USER root
RUN apk add --no-cache freetype libpng libstdc++
COPY --from=python-build /opt/python /opt/python
COPY --from=python-build /opt/venv /opt/venv
ENV PATH=/opt/venv/bin:$PATH MPLBACKEND=Agg MPLCONFIGDIR=/tmp/matplotlib
USER 65532:65532

# R from Alpine and metafor from a dated CRAN snapshot; the compilers it needs
# are removed once it is built.
FROM ${BASE} AS r
USER root
ARG CRAN=https://packagemanager.posit.co/cran/2026-12-01
RUN apk add --no-cache R R-mathlib libgfortran libstdc++ \
 && apk add --no-cache --virtual .build R-dev build-base gfortran \
 && Rscript -e "install.packages('metafor', repos = '$CRAN', Ncpus = 4); library(metafor)" \
 && apk del .build
USER 65532:65532
