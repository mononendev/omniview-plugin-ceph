#!/usr/bin/env bash
# hack/change-safety.sh: the checks that no change of the plugin can reach further than its limits. CI runs it in the
# job "Change safety" of every pull request and before every release; each step fails the build.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOWORK=off
fuzztime="${FUZZTIME:-20s}"
step() { printf '\n== %s\n' "$1"; }
step "Static analysis of the source, the reviewed list of commands, the denylist, the warnings of the documents"
go test ./hack/changesafety/
step "The gate, the runners and the plugin against the model cluster and its independent judge (exhaustive and random)"
go test -race ./pkg/cephgate/... ./pkg/sshrunner/ ./pkg/cephcmd/
go test -race -run 'Gate|Change|OptIn|Revision|Fuzz' ./pkg/plugin/
step "Fuzzing from the host's input to the command a fake ceph gets ($fuzztime each)"
go test -run '^$' -fuzz '^FuzzSendFromHostJSON$' -fuzztime "$fuzztime" ./pkg/cephgate/
go test -run '^$' -fuzz '^FuzzHostInputToArgv$' -fuzztime "$fuzztime" ./pkg/plugin/
step "Known bad changes must each fail the tests"
go run ./hack/mutants
