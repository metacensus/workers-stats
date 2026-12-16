#!/bin/sh
set -eu

image=${1:?usage: test-image.sh <image> python|r|operant}
kind=${2:?}

run() {
  script=$1
  shift
  docker run --rm --network none --read-only --tmpfs /tmp --tmpfs /workspace:mode=1777 --cap-drop ALL \
    --security-opt no-new-privileges "$@" --entrypoint sh "$image" -c "$script"
}

test "$(docker image inspect -f '{{.Config.User}}' "$image")" = 65532:65532
test "$(run 'id -u')" = 65532
run '! command -v git && ! command -v gh'

case $kind in
python|r)
  # As the sandbox pod runs it: HOME and the working directory are writable.
  run 'test "$(pwd)" = /workspace && touch "$HOME/.probe" /workspace/.probe' ;;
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
  fixture=$(cd "$(dirname "$0")/../stats/fixtures/bcg" && pwd)
  run 'stats-run /fixture/plan.json /fixture/inputs /tmp/out && cat /tmp/out/results.json' \
    -v "$fixture:/fixture:ro" | cmp - "$fixture/results.json"
  # The answerer reads the registry and checks a proposal's plan with these.
  run 'stats-run --calls | grep -q effect_sizes && stats-run --check /fixture/plan.json' -v "$fixture:/fixture:ro" ;;
r)
  run 'Rscript - <<RS
library(metafor)
fit <- rma(yi, vi, data = escalc(measure = "RR", ai = tpos, bi = tneg, ci = cpos, di = cneg, data = dat.bcg))
stopifnot(abs(coef(fit) - (-0.7145)) < 1e-3)
ok <- tryCatch({ readLines(url("http://example.com"), 1); TRUE }, error = function(e) FALSE, warning = function(w) FALSE)
stopifnot(!ok)
RS' ;;
operant)
  # Unconfigured, the worker refuses to start and names what it lacks.
  if out=$(docker run --rm --network none --read-only "$image" 2>&1); then
    echo "$image started without its configuration" >&2
    exit 1
  fi
  echo "$out" | grep -q TEMPORAL_TASK_QUEUE ;;
*)
  echo "unknown kind $kind" >&2
  exit 2 ;;
esac
echo "$image ($kind) ok"
