package changesafety

import (
	"slices"
	"testing"
)

// The runners take a vector of rbd or radosgw-admin only through toolCommand, which checks it against the tool table
// and against the runner's own list of refused words (keys and writes): dropping either fails here.
func TestTheRunnersCheckToolVectors(t *testing.T) {
	for _, fn := range []string{"(*Runner).command", "(*Toolbox).command"} {
		if !slices.Contains(calls(t, "pkg/sshrunner", fn), "toolCommand") {
			t.Errorf("%s does not check tool vectors with toolCommand", fn)
		}
	}
	if !slices.Contains(calls(t, "pkg/sshrunner", "toolCommand"), "toolVector") {
		t.Error("toolCommand does not call toolVector")
	}
	if !slices.Contains(calls(t, "pkg/sshrunner", "toolVector"), "refusedToolVector") {
		t.Error("toolVector does not refuse the words of keys and writes")
	}
	for _, fn := range []string{"(*Runner).Run", "(*Toolbox).Run"} {
		if !slices.Contains(calls(t, "pkg/sshrunner", fn), "toolLane") {
			t.Errorf("%s does not keep the tools in their lane", fn)
		}
	}
}
