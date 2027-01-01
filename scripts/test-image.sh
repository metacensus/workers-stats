#!/bin/sh
set -eu

image=${1:?usage: test-image.sh <image> python|r|operant}
kind=${2:?}
fixtures=$(cd "$(dirname "$0")/../stats/fixtures" && pwd)

run() {
  script=$1
  shift
  docker run --rm --network none --read-only --tmpfs /tmp --tmpfs /workspace:mode=1777 --cap-drop ALL \
    --security-opt no-new-privileges "$@" --entrypoint sh "$image" -c "$script"
}

test "$(docker image inspect -f '{{.Config.User}}' "$image")" = 65532:65532
test "$(run 'id -u')" = 65532
run '! command -v gh'

case $kind in
python|r)
  # As the sandbox pod runs it: HOME and the working directory are writable.
  run 'test "$(pwd)" = /workspace && touch "$HOME/.probe" /workspace/.probe'
  # git checks a project's work trees out of their bundles.
  run 'command -v git' ;;
operant)
  # git is the stager's, which clones a project and bundles it.
  run 'command -v git && command -v /bin/stager' ;;
esac

# A network call that succeeds is the failure.
if run 'curl -sS -m 3 -o /dev/null https://example.com' 2>/dev/null; then
  echo "$image reached the network" >&2
  exit 1
fi

case $kind in
python)
  run 'python3 - <<PY
import sys
import numpy, scipy.stats, pandas, statsmodels.api as sm, matplotlib.pyplot as plt
assert sys.version_info[:3] == (3, 12, 13), sys.version
x = numpy.arange(10.0)
fit = sm.OLS(2 * x + 1, sm.add_constant(x)).fit()
assert abs(fit.params[1] - 2) < 1e-9
assert abs(scipy.stats.norm.ppf(0.975) - 1.959963984540054) < 1e-12
assert pandas.Series(x).sum() == 45
plt.plot(x, x)
plt.savefig("/tmp/p.svg")
try:
    import socket
    socket.create_connection(("1.1.1.1", 53), timeout=3)
except OSError:
    pass
else:
    raise SystemExit("python reached the network")
PY'
  # The fixture plan computes the bytes the library's tests hold.
  run 'stats-run /fixtures/bcg/plan.json /fixtures/bcg/inputs /tmp/out && cat /tmp/out/results.json' \
    -v "$fixtures:/fixtures:ro" | cmp - "$fixtures/bcg/results.json"
  run 'stats-run --calls | cmp - /fixtures/calls.json && stats-run --check /fixtures/bcg/plan.json' -v "$fixtures:/fixtures:ro" ;;
r)
  run 'Rscript - <<RS
library(metafor)
fit <- rma(yi, vi, data = escalc(measure = "RR", ai = tpos, bi = tneg, ci = cpos, di = cneg, data = dat.bcg))
stopifnot(abs(coef(fit) - (-0.7145)) < 1e-3)
ok <- tryCatch({ readLines(url("http://example.com"), 1); TRUE }, error = function(e) FALSE, warning = function(w) FALSE)
stopifnot(!ok)
RS'
  # R's stats-run holds to the library's results, refusals and calls.
  run 'Rscript --vanilla /tests/parity.R /fixtures && Rscript --vanilla /tests/refused.R /fixtures && Rscript --vanilla /tests/quote.R && stats-run --calls | cmp - /fixtures/calls.json' \
    -v "$fixtures:/fixtures:ro" -v "$(cd "$(dirname "$0")/../stats-r/tests" && pwd):/tests:ro"
  # stats-run loads only the image's libraries: a package in R's default user library, under the writable HOME, is never read.
  run 'u=$(Rscript --vanilla -e "cat(path.expand(strsplit(Sys.getenv(\"R_LIBS_USER\"), \":\")[[1]][1]))") \
    && mkdir -p "$u/jsonlite" && printf "Package: jsonlite\nVersion: 0.0.0\n" > "$u/jsonlite/DESCRIPTION" \
    && ! Rscript --vanilla -e "loadNamespace(\"jsonlite\")" 2>/dev/null \
    && stats-run --calls | cmp - /fixtures/calls.json' -v "$fixtures:/fixtures:ro"
  # The operant's rerun gate passes over the fixture run in /workspace.
  run 'mkdir /workspace/inputs && cp /fixtures/bcg/plan.json /workspace/ && cp /fixtures/bcg/inputs/bcg.csv /workspace/inputs/ \
    && stats-run /workspace/plan.json /workspace/inputs /workspace/out \
    && rm -rf /tmp/rerun && stats-run /workspace/plan.json /workspace/inputs /tmp/rerun && cmp /tmp/rerun/results.json /workspace/out/results.json' \
    -v "$fixtures:/fixtures:ro" ;;
operant)
  # Unconfigured, each worker refuses to start and names what it lacks.
  for bin in /bin/worker /bin/run-chat; do
    if out=$(docker run --rm --network none --read-only --entrypoint "$bin" "$image" 2>&1); then
      echo "$image $bin started without its configuration" >&2
      exit 1
    fi
    echo "$out" | grep -q TEMPORAL_TASK_QUEUE
  done
  # The stager needs its store and a project before it reads anything.
  if out=$(docker run --rm --network none --read-only --entrypoint /bin/stager "$image" 2>&1); then
    echo "$image /bin/stager started without its configuration" >&2
    exit 1
  fi
  echo "$out" | grep -q STATS_STORE_BUCKET ;;
*)
  echo "unknown kind $kind" >&2
  exit 2 ;;
esac
echo "$image ($kind) ok"
