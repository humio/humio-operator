#!/usr/bin/env bash

set -x -o pipefail

source hack/functions.sh

# If SUITE is set, run that specific suite, otherwise run all of them. The path must be given
# explicitly: `ginkgo run` with no package argument runs only the current directory, which holds no
# test suites, so an unset SUITE failed at once with "Found no test suites". The --skip-package
# flags below only make sense for the recursive case. Mirrors run-e2e-within-kind-test-pod.sh.
if [ -n "$SUITE" ]; then
  declare -r target=./internal/controller/suite/$SUITE/...
else
  declare -r target=./internal/controller/suite/...
fi

# We skip the helpers package as those tests assumes the environment variable USE_CERT_MANAGER is not set.
# Parallel processes are opt-in: procs was pinned to 1 in 2097215f (it previously used GINKGO_NODES).
# Dummy pods are light, so DUMMY_GINKGO_PROCS>1 is the cheapest speed-up once it is proven stable.
declare -r dummy_procs=${DUMMY_GINKGO_PROCS:-1}

DUMMY_LOGSCALE_IMAGE=true ginkgo run --label-filter=dummy -timeout 90m -procs="$dummy_procs" --no-color --skip-package helpers --skip-package pfdrenderservice -v -progress "$target" | tee /proc/1/fd/1
