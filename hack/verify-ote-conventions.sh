#!/usr/bin/env bash
# Fails when origin's Ginkgo specs break the conventions OTE needs to run them as a native Ginkgo suite,
# for example a [Serial] or [sig-x] tag in a name without the matching Ginkgo decorator or label.
# `go run ./hack/otelabels test/` fixes most violations.
STARTTIME=$(date +%s)
source "$(dirname "${BASH_SOURCE}")/lib/init.sh"

# Listing specs must not need a cluster, so verify without one.
env -u KUBECONFIG go run -mod vendor ./cmd/openshift-tests verify

ret=$?; ENDTIME=$(date +%s); echo "$0 took $(($ENDTIME - $STARTTIME)) seconds"; exit "$ret"
