// Package changesafety holds the static tests of the change safety of the plugin. They read the source and the tables,
// never a cluster, and run in the job "Change safety" of CI and before each release:
//
//   - static_test.go: with go/ast and go/types, only the listed call sites start a process, open an SSH session or an
//     exec stream, hand a vector to a runner, or send a write; no other code builds a command from strings.
//   - verbs_test.go: every command the plugin can send is in testdata/commands.golden, and none is on a denylist that
//     editing the golden file cannot satisfy.
//   - docs_test.go: every harmful command in docs/checks and the README stands after a warning.
//
// hack/mutants applies known bad changes to a copy of the source and expects these and the gate's tests to fail.
package changesafety
