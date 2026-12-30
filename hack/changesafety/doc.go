// Package changesafety holds the static tests of the change safety of the plugin. They read the source and the tables,
// never a cluster, and run in the job "Change safety" of CI and before each release:
//
//   - static_test.go: with go/ast and go/types, on every platform of the release and by type: only the listed files
//     use what starts a process, an SSH session or an exec stream; only the listed sites give a runner its vector or
//     take part in a write; a runner takes a read only as a cephcmd.Vector and a write only as a ticket; no unsafe,
//     writes through reflect or go:linkname; no other code builds a command from strings.
//   - ci_test.go: the workflows run both parts of hack/change-safety.sh unconditionally, a release needs them and a
//     commit on main, and nothing skips a check on the environment.
//   - verbs_test.go: every command the plugin can send is in testdata/commands.golden, and none is on a denylist that
//     editing the golden file cannot satisfy.
//   - docs_test.go: every harmful command in docs/checks and the README stands after a warning.
//
// hack/mutants applies known bad changes to a copy of the source and expects these and the gate's tests to fail.
package changesafety
