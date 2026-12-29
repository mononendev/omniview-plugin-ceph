#!/usr/bin/env bash
# hack/change-safety.sh [checks|mutants]: the checks that no change of the plugin can reach further than its limits. CI
# runs the two parts as two jobs "Change safety" of every pull request and before every release, so that each stays
# within ten minutes on a hosted runner with an empty build cache; without an argument both run. Each step fails the
# build.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOWORK=off
part="${1:-all}"
case "$part" in all | checks | mutants) ;; *) echo "usage: hack/change-safety.sh [checks|mutants]" >&2; exit 2 ;; esac
fuzztime="${FUZZTIME:-20s}"
step() { printf '\n== %s\n' "$1"; }
if [ "$part" != mutants ]; then
	step "Static analysis of the source, the reviewed list of commands, the denylist, the warnings of the documents"
	go test ./hack/changesafety/
	# Without -race: the job "Go" runs every test with it.
	step "The gate, the runners and the plugin against the model cluster and its independent judge (exhaustive and random)"
	go test ./pkg/cephgate/... ./pkg/cephcmd/
	go test -run 'Change|OptIn|ReadPath|Approval|Keyring|Capabilit|EveryCommand' ./pkg/sshrunner/
	go test -run 'Gate|Change|OptIn|Revision|Fuzz|Preview' ./pkg/plugin/
	step "Fuzzing from the host's input to the command a fake ceph gets ($fuzztime each)"
	go test -run '^$' -fuzz '^FuzzSendFromHostJSON$' -fuzztime "$fuzztime" ./pkg/cephgate/
	go test -run '^$' -fuzz '^FuzzHostInputToArgv$' -fuzztime "$fuzztime" ./pkg/plugin/
fi
if [ "$part" != checks ]; then
	step "Known bad changes must each fail the tests"
	# One build of what the mutants share, before four of them build at once; -trimpath as the mutants build.
	go test -trimpath -run '^$' ./pkg/cephgate/ ./pkg/sshrunner/ ./pkg/plugin/ ./hack/changesafety/
	go run ./hack/mutants
fi
