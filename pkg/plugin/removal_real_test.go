//go:build !windows

package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"github.com/omniviewdev/systems-broker/pkg/nodebroker"

	"github.com/mononendev/omniview-plugin-ceph/pkg/broker"
	"github.com/mononendev/omniview-plugin-ceph/pkg/shelves"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// standInSource is a broker that nobody can run: a manifest and an artifact of the version of the library in this
// binary, as scripts/embed-broker.sh writes them. It is enough for the library's own kept-copy scripts, which run on
// the test's node with the shell, so these tests need no embedded broker and run in CI.
func standInSource(t *testing.T) *nodebroker.Source {
	t.Helper()
	version := ""
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == nodebroker.Module {
				version = dep.Version
			}
		}
	}
	if version == "" {
		// Never a skip: a test of the real library that is skipped proves nothing, and a tagged version is always in the build.
		t.Fatal("the library's version is not in this build")
	}
	// The node runs it only as a program that ends at once: the start fails after it was stored.
	binary := []byte("#!/bin/sh\necho last-words-of-the-broker >&2\nexit 1\n")
	digest := sha256.Sum256(binary)
	name := "systems-broker_" + version + "_linux_amd64"
	manifest := fmt.Sprintf(`{"schema_version":1,"artifacts":[{"name":%q,"platform":"linux","arch":"amd64","version":%q,"sha256":%q,"size":%d,`+
		`"protocol":{"min":1,"max":1},"build":{"commit":"abcdef0","time":"2026-12-31T00:00:00Z","go_version":"go1.27.4"}}]}`,
		name, version, hex.EncodeToString(digest[:]), len(binary))
	return nodebroker.NewSource(fstest.MapFS{"manifest.json": {Data: []byte(manifest)}, name: {Data: binary, Mode: 0o755}}, "omniview-ceph-test")
}

// emptyScope is scope=” of the library's check script, as it reads inside the sh -c command.
const emptyScope = "scope='\"'\"''\"'\"'"

// ownScope is scope='own' of the removal, as it reads inside the sh -c command.
const ownScope = "scope='\"'\"'own'\"'\"'"

func keptCopies(home string) int {
	entries, _ := os.ReadDir(filepath.Join(home, ".systems-broker-kept-v1"))
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "bin-") {
			n++
		}
	}
	return n
}

// keptLab is a session over SSH with a kept copy that this installation made with the stand-in broker, on a node whose
// check commands a test can break.
func keptLab(t *testing.T) (*session, string, *sshdtest.Node, *atomic.Bool, *atomic.Bool) {
	t.Helper()
	source := broker.Source
	broker.Source = standInSource(t)
	t.Cleanup(func() { broker.Source = source })
	c := sshdtest.NewCluster(t)
	c.Extra = "broker: {enabled: true, keep_broker: true}\n"
	node := c.Add("n1", testFSID)
	// The library refuses a home that others may write to, whatever the umask of the test run made of it.
	if err := os.Chmod(filepath.Dir(node.TmpDir()), 0o700); err != nil {
		t.Fatal(err)
	}
	node.NoTerminal()
	var fail, hang atomic.Bool
	node.OnCommand(func(command string) sshdtest.Fate {
		// The check of the kept directory is the library's script with an empty scope; the removal has scope 'own'.
		if strings.Contains(command, "SB1K") && strings.Contains(command, emptyScope) && fail.Load() {
			return sshdtest.FateFail
		}
		// hang: the removal itself does not answer, so it is not known if it went through.
		if strings.Contains(command, "SB1K") && strings.Contains(command, ownScope) && hang.Load() {
			return sshdtest.FateHang
		}
		return sshdtest.FateRun
	})
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(c, "mode: plain")})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	s, _ := h.sessionOf(t, "lab")
	home := filepath.Dir(node.TmpDir())
	// The first start uploads the stand-in, stores it as the kept copy and fails to run it: the copy stays.
	for deadline := time.Now().Add(8 * time.Second); keptCopies(home) == 0; time.Sleep(100 * time.Millisecond) {
		lease, err := s.brokers.Acquire(ctx, "n1")
		if err == nil {
			lease.Release()
		}
		if time.Now().After(deadline) {
			st := s.brokers.Status("n1")
			t.Fatalf("the stand-in was not kept: %v %+v %+v", err, st.Kept, errors.Unwrap(err))
		}
	}
	s.brokers.Retry("n1")
	return s, home, node, &fail, &hang
}

// The removal works and the check after it fails: the real library says so in its own words, and the plugin takes it
// as removed and not checked: the host stays stopped, nothing is uploaded again, and what the node keeps is not known.
// When the library words that check otherwise, this goes red.
func TestARemovalWhoseCheckFailsIsRemovedAndNotChecked(t *testing.T) {
	s, home, _, fail, _ := keptLab(t)
	fail.Store(true)
	out := s.runBrokerActionAnswer(t, actionBrokerRemove, map[string]any{"host": "n1"})
	if out["state"] != "unknown" || out["removable"] != false {
		t.Fatalf("%v", out)
	}
	if keptCopies(home) != 0 {
		t.Fatal("the removal did not remove the copy")
	}
	held, ok := s.drives.heldFor("n1")
	if !ok || held.Reason != wordsRemovedUnchecked {
		t.Fatalf("held %+v", held)
	}
	before := keptCopies(home)
	if got := s.topologies(context.Background(), []string{"n1"}, brokerOn, time.Time{})["n1"]; got.State != shelves.HostStopped || keptCopies(home) != before {
		t.Fatalf("a view after it: %+v", got)
	}
}

// The time ends during the check: it is not known if the copy was removed. The host stays stopped, with the words of
// both plugins, and the next check that gets an answer turns them into "stopped at your request". A page that is left
// while the removal runs does not end it.
func TestARemovalThatRunsOutOfTimeIsNotKnownAndStaysStopped(t *testing.T) {
	s, _, _, _, hang := keptLab(t)
	short := keptTimeout
	keptTimeout = 3 * time.Second
	t.Cleanup(func() { keptTimeout = short })
	hang.Store(true)
	// The page that asked is gone at once.
	gone, leave := context.WithCancel(context.Background())
	leave()
	out := s.runBrokerActionAnswerWith(t, gone, actionBrokerRemove, map[string]any{"host": "n1"})
	if out["state"] != "unknown" {
		t.Fatalf("%v", out)
	}
	held, _ := s.drives.heldFor("n1")
	if held.State != shelves.HostStopped || held.Reason != wordsRemovalUnknown {
		t.Fatalf("held %+v", held)
	}
	hang.Store(false)
	s.runBrokerActionAnswer(t, actionBrokerKept, map[string]any{"host": "n1"})
	if held, _ = s.drives.heldFor("n1"); held.Reason != wordsStoppedAfter {
		t.Fatalf("after a check: %+v", held)
	}
}

// A removal that was confirmed does not end because the page is left: it runs to its end on its own bounded context.
func TestAConfirmedRemovalSurvivesThePageThatAskedIt(t *testing.T) {
	s, home, _, _, _ := keptLab(t)
	gone, leave := context.WithCancel(context.Background())
	leave()
	out := s.runBrokerActionAnswerWith(t, gone, actionBrokerRemove, map[string]any{"host": "n1"})
	if out["state"] != "none" {
		t.Fatalf("%v", out)
	}
	if held, _ := s.drives.heldFor("n1"); held.Reason != wordsRemoved || keptCopies(home) != 0 {
		t.Fatalf("held %+v, %d copies", held, keptCopies(home))
	}
}

// A broker that ends at once ends the start at once, and the page says its exit status; the broker's own last words are
// for the log and never on the page.
func TestABrokerThatEndsAtOnceIsToldByItsExitStatusAndNotByItsLastWords(t *testing.T) {
	s, _, _, _, _ := keptLab(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	begun := time.Now()
	_, err := s.brokers.Acquire(ctx, "n1")
	if err == nil {
		t.Fatal("a broker that cannot run started")
	}
	if took := time.Since(begun); took > 15*time.Second {
		t.Fatalf("the start waited %s for a broker that had ended", took)
	}
	got := s.brokerFailure(ctx, "n1", err)
	if !strings.Contains(got.Reason, "exit status 1") || strings.Contains(got.Reason+got.Fix, "last-words-of-the-broker") || strings.Contains(got.Reason+got.Fix, "last words above") {
		t.Fatalf("the page says %q %q", got.Reason, got.Fix)
	}
}

// Where this installation has no reference on the node, the copy is only used by others: the removal is refused by the
// library with its own words, and the page says the same as the Proxmox VE plugin.
func TestARemovalWithoutAnOwnReferenceRemovesNothingAndSaysSo(t *testing.T) {
	s, home, _, _, _ := keptLab(t)
	dir := filepath.Join(home, ".systems-broker-kept-v1")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "ref-") {
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			// The reference of another installation, and ours gone.
			if err = os.WriteFile(filepath.Join(dir, "ref-"+strings.Repeat("ab", 16)), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(filepath.Join(dir, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	kept := s.runBrokerActionAnswer(t, actionBrokerKept, map[string]any{"host": "n1"})
	if kept["text"] != wordsOthersUse || kept["removable"] != false {
		t.Fatalf("the check says %v", kept)
	}
	_, err := s.runBrokerAction(context.Background(), resource.ActionRequest{Action: actionBrokerRemove, Input: mustValue(t, map[string]any{"host": "n1"})})
	if err == nil || !strings.Contains(err.Error(), "Nothing was removed: this installation has no reference on the node") {
		t.Fatalf("the removal says %v", err)
	}
	if keptCopies(home) != 1 {
		t.Fatal("the copy of others was removed")
	}
}

// The connection is cut while the removal runs (not only a command that hangs): the removal ends with its time, its
// session is closed and gives its place back, the host stays stopped as "not known", and Try again frees it for a new
// start and a new removal within the limit.
func TestARemovalWhoseConnectionIsCutEndsWithItsTimeAndTheHostIsFreeForTryAgain(t *testing.T) {
	s, home, node, _, hang := keptLab(t)
	short := keptTimeout
	keptTimeout = 3 * time.Second
	t.Cleanup(func() { keptTimeout = short })
	hang.Store(true)
	done := make(chan map[string]any, 1)
	go func() { done <- s.runBrokerActionAnswer(t, actionBrokerRemove, map[string]any{"host": "n1"}) }()
	// The removal is on the node and does not answer: the connection goes away.
	for deadline := time.Now().Add(10 * time.Second); node.OpenSessions() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the removal did not reach the node")
		}
	}
	node.DropConns()
	select {
	case out := <-done:
		if out["state"] != "unknown" {
			t.Fatalf("%v", out)
		}
	case <-time.After(keptTimeout + 10*time.Second):
		t.Fatal("the removal did not end with its time after the connection was cut")
	}
	if held, _ := s.drives.heldFor("n1"); held.Reason != wordsRemovalUnknown && held.Reason != wordsRemovedUnchecked {
		t.Fatalf("held %+v", held)
	}
	// Try again: the hold goes, the node answers again, and the host is free for a new start and a new removal.
	hang.Store(false)
	s.drives.forget("n1")
	s.brokers.Retry("n1")
	freed := make(chan struct{})
	go func() {
		defer close(freed)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if lease, err := s.brokers.Acquire(ctx, "n1"); err == nil {
			lease.Release()
		}
	}()
	select {
	case <-freed:
	case <-time.After(40 * time.Second):
		t.Fatal("the host is not free for a new start after Try again")
	}
	s.drives.forget("n1")
	if err := s.drives.remove("n1", func() (string, error) { return wordsRemoved, nil }); err != nil {
		t.Fatalf("a new removal is refused: %v", err)
	}
	if keptCopies(home) > 1 {
		t.Fatal("more than one copy")
	}
}
