package plugin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
)

const storeFSID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"

func oneAcceptance() analysis.Acceptance {
	return analysis.Acceptance{Scope: analysis.ScopeRule, Kind: analysis.RiskHostLoss, Rule: "ssd_osd", Domain: "osd", Steps: []string{"take default~ssd", "choose firstn 0 type osd", "emit"},
		Hosts: []string{"hostA", "hostB"}, Pools: []analysis.AcceptedPool{{Name: "vm-ssd", Loss: "data_lost"}}, Note: "homelab", At: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
}

// The file is a person's to read: by fsid, YAML with what it means on top, written whole, and read again by a new
// process as it was written.
func TestAcceptedFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := newAcceptedStore(dir)
	if st := s.state(storeFSID); st.problem != "" || len(st.list) != 0 {
		t.Fatalf("no file: %+v", st)
	}
	a := oneAcceptance()
	if err := s.update(storeFSID, func(l []analysis.Acceptance) ([]analysis.Acceptance, error) { return append(l, a), nil }); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, storeFSID+".yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{"# Risks of the design of the Ceph cluster with this fsid", "fsid: " + storeFSID, "scope: rule", "failure_domain: osd", "accepted_at: 2026-12-29T10:00:00Z", "note: homelab", "- name: vm-ssd"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, ".accepted-*")); len(leftovers) != 0 {
		t.Errorf("temporary files left: %v", leftovers)
	}
	// A restart: another store reads what this one wrote.
	again := newAcceptedStore(dir).state(storeFSID)
	if again.problem != "" || len(again.list) != 1 || again.list[0].Key() != a.Key() || !again.list[0].At.Equal(a.At) || again.list[0].Note != "homelab" {
		t.Errorf("read again: %+v", again)
	}
	if _, err := newAcceptedStore(dir).path("../../etc/passwd"); err == nil {
		t.Error("a name that is no fsid makes a path")
	}
}

// A broken file accepts nothing and says why; it is not overwritten. A file that is being saved is read once it has
// been left alone: the checks do not flap.
func TestBrokenAcceptedFileAcceptsNothing(t *testing.T) {
	dir := t.TempDir()
	s := newAcceptedStore(dir)
	a := oneAcceptance()
	if err := s.update(storeFSID, func(l []analysis.Acceptance) ([]analysis.Acceptance, error) { return append(l, a), nil }); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, storeFSID+".yaml")
	good := s.state(storeFSID)
	for name, text := range map[string]string{
		"not yaml":      "fsid: [",
		"unknown key":   "fsid: " + storeFSID + "\naccepted:\n  - {scope: rule, kind: host-loss, rule: r, failure_domain: osd, accepted_at: 2026-12-29T10:00:00Z, color: red}\n",
		"other cluster": "fsid: 11111111-2222-3333-4444-555555555555\naccepted: []\n",
		"a fault":       "fsid: " + storeFSID + "\naccepted:\n  - {scope: risk, kind: host-loss, risk: OSD_DOWN, accepted_at: 2026-12-29T10:00:00Z}\n",
		"twice":         "fsid: " + storeFSID + "\naccepted:\n  - {scope: all, kind: host-loss, failure_domain: osd, accepted_at: 2026-12-29T10:00:00Z}\n  - {scope: all, kind: host-loss, failure_domain: osd, accepted_at: 2026-12-29T11:00:00Z}\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		// Just written: what was read before holds.
		s.now = time.Now
		if st := s.state(storeFSID); st.problem != "" || len(st.list) != 1 {
			t.Errorf("%s: read while it may be written: %+v", name, st)
		}
		s.now = func() time.Time { return time.Now().Add(time.Minute) }
		st := s.state(storeFSID)
		if st.problem == "" || len(st.list) != 0 || !strings.Contains(st.problem, path) || !strings.Contains(st.problem, "nothing is accepted") || st.gen == good.gen {
			t.Errorf("%s: %+v", name, st)
		}
		if err := s.update(storeFSID, func(l []analysis.Acceptance) ([]analysis.Acceptance, error) { return nil, nil }); err == nil {
			t.Errorf("%s: a broken file was overwritten", name)
		}
		if raw, _ := os.ReadFile(path); string(raw) != text {
			t.Errorf("%s: the file changed", name)
		}
		// Put back as it was, for the next case.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := s.update(storeFSID, func(l []analysis.Acceptance) ([]analysis.Acceptance, error) { return append(l, a), nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte("# only a comment\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := s.state(storeFSID); st.problem != "" || len(st.list) != 0 {
		t.Errorf("a file of comments: %+v", st)
	}
	if err := os.Chmod(path, 0); err == nil && os.Getuid() != 0 {
		if err := os.WriteFile(path, []byte("x"), 0o600); err == nil {
			t.Fatal("chmod 0 did not take")
		}
		if err := os.Chtimes(path, time.Now(), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if st := s.state(storeFSID); st.problem == "" {
			t.Errorf("an unreadable file: %+v", st)
		}
	}
}

// End to end through the SDK's transport: a person accepts a risk on the cluster record, it leaves the next actions
// and its check clears, a fault stays, the file holds it, a new provider (a restart) still has it, and stopping brings
// it back. An agent is offered no action that writes.
func TestAcceptARiskEndToEnd(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "full")
	pinned, _ := h.pinned(ctx, t, "full")
	clusters, err := h.list(pinned, t, "full", typeCluster)
	if err != nil || len(clusters) != 1 {
		t.Fatalf("cluster: %v", err)
	}
	ref := clusters[0].Reference
	next := func() nextActionsOutput {
		t.Helper()
		value, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionNextActions, Input: mustValue(t, map[string]any{})})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(mustNative(t, value))
		var out nextActionsOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	run := func(action string, input map[string]any) error {
		_, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Reference: ref, Action: action, Input: mustValue(t, input)})
		return err
	}
	has := func(out nextActionsOutput, id string) *analysis.Action {
		for i := range out.Actions {
			if out.Actions[i].ID == id {
				return &out.Actions[i]
			}
		}
		return nil
	}
	poolFact := func() string {
		t.Helper()
		pools, err := h.list(pinned, t, "full", typePool)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pools {
			if p.Reference.Address.ID == "6" && p.Derived != nil {
				raw, _ := json.Marshal(p.Derived.Facts["poolRedundancy"])
				return string(raw)
			}
		}
		t.Fatal("no pool 6 with facts")
		return ""
	}

	before := next()
	min := has(before, "POOL_MIN_SIZE_ONE")
	if min == nil || min.Accept == nil || has(before, "OSD_DOWN") == nil || has(before, "OSD_DOWN").Accept != nil || len(before.Accepted) != 0 {
		t.Fatalf("before: %+v", before.Actions)
	}
	if err := run(actionAcceptRisk, map[string]any{"risk": "OSD_DOWN", "scope": "risk"}); codeOf(err) != "NOT_FOUND" {
		t.Errorf("a fault accepted: %v", err)
	}
	if err := run(actionAcceptRisk, map[string]any{"risk": "POOL_MIN_SIZE_ONE", "scope": "rule"}); codeOf(err) != "INVALID_INPUT" {
		t.Errorf("min_size 1 accepted for a rule: %v", err)
	}
	if err := run(actionAcceptRisk, map[string]any{"risk": "POOL_MIN_SIZE_ONE", "scope": "risk", "note": "two copies are enough here"}); err != nil {
		t.Fatal(err)
	}
	after := next()
	if has(after, "POOL_MIN_SIZE_ONE") != nil || has(after, "OSD_DOWN") == nil || len(after.Accepted) != 1 || after.Accepted[0].Note != "two copies are enough here" ||
		len(after.Accepted[0].Hides) != 1 || after.AcceptedFile == "" || after.AcceptedProblem != "" {
		t.Fatalf("after: %+v %+v", after.Actions, after.Accepted)
	}
	if got := poolFact(); !strings.Contains(got, `"state":"accepted"`) {
		t.Errorf("pool 6 facts %s", got)
	}
	if raw, err := os.ReadFile(after.AcceptedFile); err != nil || !strings.Contains(string(raw), "risk: POOL_MIN_SIZE_ONE") || !strings.Contains(after.AcceptedFile, before.FSID+".yaml") {
		t.Errorf("file %s: %s %v", after.AcceptedFile, raw, err)
	}
	// A restart: a new store over the same directory.
	h.provider.accepted = newAcceptedStore("")
	session, _ := h.sessionOf(t, "full")
	session.accepted = h.provider.accepted
	if again := next(); has(again, "POOL_MIN_SIZE_ONE") != nil || len(again.Accepted) != 1 {
		t.Errorf("after a restart: %+v", again.Accepted)
	}
	if err := run(actionStopAccepting, map[string]any{"key": after.Accepted[0].Key}); err != nil {
		t.Fatal(err)
	}
	if back := next(); has(back, "POOL_MIN_SIZE_ONE") == nil || len(back.Accepted) != 0 {
		t.Errorf("stopped: %+v", back.Accepted)
	}
	if got := poolFact(); !strings.Contains(got, `"state":"min-size-one"`) {
		t.Errorf("pool 6 facts after stopping %s", got)
	}
	for _, d := range acceptDescriptors() {
		if d.Effect != sdkaction.EffectWrite || d.Presentation == nil || d.Presentation.Agent == nil || *d.Presentation.Agent || !d.Hidden {
			t.Errorf("%s is offered to agents or menus", d.ID)
		}
	}
	if slices.ContainsFunc(acceptDescriptors(), func(d sdkaction.Descriptor) bool { return d.ID == actionNextActions }) {
		t.Error("next_actions is a write")
	}
}

func mustNative(t *testing.T, v resource.Value) any {
	t.Helper()
	n, err := resource.NativeFromValue(v)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
