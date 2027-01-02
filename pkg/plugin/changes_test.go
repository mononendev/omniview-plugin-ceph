package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// cephWrites is the runner of a cluster that takes changes: the recorded fixtures for every read, and the commands of
// the change table applied to its OSD map. It can refuse them as Ceph does without the capability, lose the connection
// before or after a write, and stop answering the read after a write.
type cephWrites struct {
	*cephcmdtest.Runner
	mu sync.Mutex
	// writes are the change vectors that reached the cluster.
	writes [][]string
	// sent are those that were sent, also when the connection was lost before they reached it.
	sent    int
	refuse  bool // Ceph answers EACCES, or einval when it is set
	einval  bool
	cutPre  bool // the connection is lost before the command reaches the monitors
	cutPost bool // the command is applied, and the connection is lost before the answer
	deaf    bool // after a write, nothing answers any more
	gone    bool
	// only, when not nil, are the OSD ids an out or an in applies to: the monitors take part of the command.
	only []int
	// before runs right before a write is applied: another person changes the cluster.
	before func(r *cephWrites)
	// beforeArgv runs right before the runner takes the vector of the ticket, once it is connected.
	beforeArgv func()
}

func newCephWrites(t *testing.T) *cephWrites {
	t.Helper()
	r, err := cephcmdtest.NewRunner("../cephcmd/testdata/fixtures/squid")
	if err != nil {
		t.Fatal(err)
	}
	return &cephWrites{Runner: r}
}

func isChange(argv []string) (cephcmd.Spec, []string, bool) {
	body := argv[:len(argv)-2]
	for _, s := range cephcmd.ChangeTable() {
		head := append(s.ConnectArgs(), s.Prefix...)
		if len(body) > len(head) && slices.Equal(body[:len(head)], head) {
			return s, body[len(head):], true
		}
	}
	return cephcmd.Spec{}, nil, false
}

// edit changes the OSD map of the fixture and makes a new epoch.
func (r *cephWrites) edit(change func(dump map[string]any)) {
	var dump map[string]any
	_ = json.Unmarshal(r.File("osd_dump.json"), &dump)
	change(dump)
	dump["epoch"] = dump["epoch"].(float64) + 1
	raw, _ := json.Marshal(dump)
	r.Set("osd_dump.json", raw)
	// status says the new epoch, so that the connection reads the map again, and counts the OSDs of the map.
	var status map[string]any
	_ = json.Unmarshal(r.File("status.json"), &status)
	var counts struct {
		OSDs []struct{ Up, In int } `json:"osds"`
	}
	_ = json.Unmarshal(raw, &counts)
	up, in := 0, 0
	for _, o := range counts.OSDs {
		up, in = up+o.Up, in+o.In
	}
	osdmap := status["osdmap"].(map[string]any)
	osdmap["epoch"], osdmap["num_up_osds"], osdmap["num_in_osds"] = dump["epoch"], up, in
	raw, _ = json.Marshal(status)
	r.Set("status.json", raw)
}

// waitFlag waits until the snapshot shows the flag set or cleared.
func waitFlag(t *testing.T, s *session, flag string, set bool) {
	t.Helper()
	waitFor(t, s, func(snap *cluster.Snapshot) bool { return slices.Contains(snap.Flags, flag) == set })
}

func (r *cephWrites) apply(spec cephcmd.Spec, args []string) {
	r.edit(func(dump map[string]any) {
		switch spec.Name {
		case cephcmd.CmdOSDSet, cephcmd.CmdOSDUnset:
			var flags []string
			for _, f := range dump["flags_set"].([]any) {
				if f != args[0] {
					flags = append(flags, f.(string))
				}
			}
			if spec.Name == cephcmd.CmdOSDSet {
				flags = append(flags, args[0])
			}
			slices.Sort(flags)
			dump["flags_set"] = flags
		case cephcmd.CmdOSDOut, cephcmd.CmdOSDIn:
			for _, a := range args {
				id, _ := strconv.Atoi(a)
				if r.only != nil && !slices.Contains(r.only, id) {
					continue
				}
				for _, o := range dump["osds"].([]any) {
					if o := o.(map[string]any); int(o["osd"].(float64)) == id {
						if spec.Name == cephcmd.CmdOSDOut {
							o["in"], o["weight"] = 0, 0
						} else {
							o["in"], o["weight"] = 1, 1
						}
					}
				}
			}
		}
	})
}

// Run answers the reads; a change is refused here, as the runners of the plugin refuse it.
func (r *cephWrites) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	if _, _, change := isChange(argv); change {
		return cephcmd.Output{}, cephcmd.ErrNotAllowed
	}
	r.mu.Lock()
	gone := r.gone
	r.mu.Unlock()
	if gone {
		return cephcmd.Output{}, fmt.Errorf("the host is gone: %w", cephcmd.ErrTransport)
	}
	return r.Runner.Run(ctx, v, limits)
}

// Write takes a change only as an approval of the change gate.
func (r *cephWrites) Write(ctx context.Context, t *cephgate.Ticket, limits cephcmd.Limits) (cephcmd.Output, error) {
	if r.beforeArgv != nil {
		r.beforeArgv()
	}
	argv, err := t.Argv()
	if err != nil {
		return cephcmd.Output{}, err
	}
	spec, args, change := isChange(argv)
	if !change {
		return cephcmd.Output{}, cephcmd.ErrNotAllowed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gone {
		return cephcmd.Output{}, fmt.Errorf("the host is gone: %w", cephcmd.ErrTransport)
	}
	r.sent++
	r.gone = r.deaf
	if r.before != nil {
		r.before(r)
	}
	switch {
	case r.cutPre:
		return cephcmd.Output{}, fmt.Errorf("connection lost: %w", cephcmd.ErrTransport)
	case r.refuse && r.einval:
		return cephcmd.Output{ExitCode: 22, Stderr: []byte("Error EINVAL: invalid command")}, nil
	case r.refuse:
		return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil
	}
	r.writes = append(r.writes, slices.Clone(argv))
	r.apply(spec, args)
	if r.cutPost {
		return cephcmd.Output{}, fmt.Errorf("connection lost: %w", cephcmd.ErrTransport)
	}
	return cephcmd.Output{Stderr: []byte(string(spec.Name) + " done")}, nil
}

const changesFile = "clusters:\n  - {id: full, name: Full, hosts: [ceph2.lan], changes: true, run: {mode: plain, user: ro, change_user: rw}}\n  - {id: lab, name: Lab, hosts: [ceph1.lan], run: {mode: plain}}\n"

// startWrites starts the connection "full" on a cluster that takes changes. prep changes the cluster before the start.
func startWrites(t *testing.T, file string, prep ...func(w *cephWrites)) (*harness, *cephWrites, *session) {
	t.Helper()
	h := newHarnessOpts(t, harnessOptions{Ceph: file})
	w := newCephWrites(t)
	for _, f := range prep {
		f(w)
	}
	h.fixtures = w.Runner
	h.override = map[string]cephcmd.Runner{"full": w}
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "full")
	s, _ := h.sessionOf(t, "full")
	return h, w, s
}

func clusterRef(s *session) resource.ResourceReference {
	fsid := s.cluster.FSID()
	return resource.ResourceReference{Address: resource.ResourceAddress{Provider: providerID, Authority: "authority", Type: typeCluster, Scope: []resource.ScopeEntry{}, ID: fsid}, Incarnation: &fsid}
}

func changeReq(t *testing.T, s *session, action string, input map[string]any) resource.ActionRequest {
	return resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Reference: clusterRef(s), Action: action, Input: mustValue(t, input)}
}

// changeIDs are the ids of the changes among ds: the bookkeeping of accepted risks is offered on every connection.
func changeIDs(ds []sdkaction.Descriptor) []string {
	var out []string
	for _, id := range actionIDs(ds) {
		if slices.Contains([]string{actionSetFlag, actionUnsetFlag, actionOutOSDs, actionInOSDs, actionRemoveLeftover, actionOSDOut, actionOSDIn}, id) {
			out = append(out, id)
		}
	}
	return out
}

func actionIDs(ds []sdkaction.Descriptor) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.ID)
	}
	return out
}

// Without `changes: true` the plugin offers no change, a call that comes anyway is refused before anything is sent,
// and the runner would refuse it too (sshrunner tests).
func TestAConnectionWithoutTheOptInStaysReadOnly(t *testing.T) {
	h, w, s := startWrites(t, strings.NewReplacer("changes: true, ", "", ", change_user: rw", "").Replace(changesFile))
	ctx := context.Background()
	for _, typ := range []string{typeCluster, typeOSD, typePool} {
		ds, err := h.provider.GetActions(ctx, resource.AccessRoute{Connection: "full"}, typ)
		if err != nil {
			t.Fatal(err)
		}
		if len(changeIDs(ds)) != 0 {
			t.Errorf("%s offers %v", typ, actionIDs(ds))
		}
	}
	for _, action := range []string{actionSetFlag, actionUnsetFlag, actionOutOSDs, actionRemoveLeftover} {
		req := changeReq(t, s, action, map[string]any{"flag": "noscrub", "osds": []any{1}, "revision": "c1:x"})
		_, err := h.provider.runChange(ctx, s, req)
		if !resource.IsWriteRefused(err) || codeOf(err) != "FORBIDDEN" {
			t.Errorf("%s: %v", action, err)
		}
		if _, err := h.provider.previewChange(ctx, s, req); codeOf(err) != "FORBIDDEN" {
			t.Errorf("%s preview: %v", action, err)
		}
	}
	if _, err := h.provider.planChangeAction(ctx, s, resource.ActionRequest{Action: actionPlanChange, Input: mustValue(t, map[string]any{"action": actionSetFlag, "flag": "noscrub"})}); codeOf(err) != "FORBIDDEN" {
		t.Errorf("plan: %v", err)
	}
	if w.sent != 0 {
		t.Fatalf("%d writes sent", w.sent)
	}
	snap, _ := s.current()
	if snap.Changes {
		t.Fatal("the cluster says changes are on")
	}
}

func TestTheChangeActionsAreForPeopleOnly(t *testing.T) {
	h, _, _ := startWrites(t, changesFile)
	ctx := context.Background()
	cl, err := h.provider.GetActions(ctx, resource.AccessRoute{Connection: "full"}, typeCluster)
	if err != nil {
		t.Fatal(err)
	}
	osd, err := h.provider.GetActions(ctx, resource.AccessRoute{Connection: "full"}, typeOSD)
	if err != nil {
		t.Fatal(err)
	}
	if got := changeIDs(cl); !slices.Equal(got, []string{actionSetFlag, actionUnsetFlag, actionOutOSDs, actionInOSDs, actionRemoveLeftover}) {
		t.Fatalf("cluster actions %v", got)
	}
	all := append(cl, osd...)
	if err := sdkaction.ValidateAuthoredCatalog(all); err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		if isAcceptAction(d.ID) || isBrokerAction(d.ID) {
			// The broker section's actions are checked by TestTheRemovalOfTheKeptBrokerIsNotOfferedToAgents.
			continue
		}
		if d.AgentEligible() || d.Effect != sdkaction.EffectWrite || d.Preview != sdkaction.PreviewDryRun || d.Confirmation == nil {
			t.Errorf("%s: %+v", d.ID, d)
		}
	}
	if err := sdkaction.ValidateAuthoredCatalog([]sdkaction.Descriptor{planDescriptor()}); err != nil || planDescriptor().AgentEligible() {
		t.Fatalf("plan: %v", err)
	}
}

func previewOf(t *testing.T, h *harness, s *session, action string, input map[string]any) sdkaction.Preview {
	t.Helper()
	p, err := h.provider.previewChange(context.Background(), s, changeReq(t, s, action, input))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("preview %+v: %v", p, err)
	}
	return p
}

func run(t *testing.T, h *harness, s *session, action string, input map[string]any, revision string) (map[string]any, error) {
	t.Helper()
	req := changeReq(t, s, action, input)
	if revision != "" {
		req.ExpectedRevision = &revision
	}
	v, err := h.provider.runChange(context.Background(), s, req)
	if err != nil {
		return nil, err
	}
	native, _ := resource.NativeFromValue(v)
	out, _ := native.(map[string]any)
	return out, nil
}

func TestASetFlagIsPreviewedMadeOnceAndOffersItsUndo(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	if len(p.Blockers) != 0 || p.Revision == "" || len(p.Changes) != 1 || p.Changes[0].Path != "/flags/noscrub" ||
		!slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "Scrubs stop") }) ||
		!slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "Also set: noout") }) {
		t.Fatalf("%+v", p)
	}
	out, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision)
	if err != nil || out["outcome"] != "done" || out["undo"].(map[string]any)["action"] != actionUnsetFlag {
		t.Fatalf("%v %v", out, err)
	}
	if len(w.writes) != 1 || !slices.Equal(w.writes[0][2:], []string{"osd", "set", "noscrub", "--format", "json"}) {
		t.Fatalf("writes %v", w.writes)
	}
	// The same press again: the flag is set now, so the cluster is not as previewed and nothing is sent.
	if _, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision); !resource.IsWriteRefused(err) || len(w.writes) != 1 {
		t.Fatalf("second run: %v, %d writes", err, len(w.writes))
	}
	// No revision, no run.
	if _, err := run(t, h, s, actionUnsetFlag, map[string]any{"flag": "noscrub"}, ""); !resource.IsWriteRefused(err) || codeOf(err) != "INVALID_REQUEST" {
		t.Fatalf("%v", err)
	}
}

// Somebody changes the cluster between the dry run and the run: the run reads the OSD map again and sends nothing.
func TestAConflictWritesNothing(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"})
	w.edit(func(d map[string]any) { d["flags_set"] = []any{"noout", "noscrub"} })
	_, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"}, p.Revision)
	if !resource.IsWriteRefused(err) || codeOf(err) != "CONFLICT" || !strings.Contains(fmt.Sprint(err), "noscrub") || w.sent != 0 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

func TestCephsRefusalIsNotChangedOnlyAfterTheRead(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	w.refuse = true
	p := previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"})
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "Somebody may have set it for a reason") }) {
		t.Fatalf("%+v", p)
	}
	_, err := run(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"}, p.Revision)
	if !resource.IsWriteRefused(err) || codeOf(err) != "PERMISSION_DENIED" || !strings.Contains(fmt.Sprint(err), "EACCES") || !strings.Contains(fmt.Sprint(err), "capabilities of the change user") {
		t.Fatalf("%v", err)
	}
	// A refusal that is not of the capabilities does not send the person to them.
	w.einval = true
	p = previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"})
	_, err = run(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"}, p.Revision)
	if codeOf(err) != "PERMISSION_DENIED" || !strings.Contains(fmt.Sprint(err), "EINVAL") || strings.Contains(fmt.Sprint(err), "capabilities") {
		t.Fatalf("%v", err)
	}
	w.einval = false
	// Ceph refuses, and somebody else changed the cluster meanwhile: nothing proves that nothing was made.
	w.before = func(r *cephWrites) {
		r.edit(func(d map[string]any) { d["flags_set"] = []any{"noout", "nodeep-scrub"} })
	}
	p = previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"})
	_, err = run(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"}, p.Revision)
	if resource.IsWriteRefused(err) || codeOf(err) != "UNAVAILABLE" {
		t.Fatalf("%v", err)
	}
}

func TestALostConnectionIsNotKnownUntilTheReadSaysSo(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	// Applied, and the answer lost: the read after shows it.
	w.cutPost = true
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "nodeep-scrub"})
	out, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "nodeep-scrub"}, p.Revision)
	if err != nil || out["outcome"] != "done" {
		t.Fatalf("%v %v", out, err)
	}
	waitFlag(t, s, "nodeep-scrub", true)
	// Lost before it arrived: the read shows nothing, which does not prove that it will not arrive.
	w.cutPost, w.cutPre = false, true
	p = previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"})
	if _, err = run(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"}, p.Revision); resource.IsWriteRefused(err) || codeOf(err) != "UNAVAILABLE" {
		t.Fatalf("%v", err)
	}
	// Nothing answers after the write: not known.
	w.cutPre, w.deaf = false, true
	p = previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	if _, err = run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision); resource.IsWriteRefused(err) || !strings.Contains(fmt.Sprint(err), "not known") {
		t.Fatalf("%v", err)
	}
}

// Two presses at once make one change.
func TestTwoChangesAtOnceMakeOne(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { _, errs[i] = run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision) })
	}
	wg.Wait()
	if len(w.writes) != 1 || (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("%d writes, %v", len(w.writes), errs)
	}
	for _, err := range errs {
		if err != nil && !resource.IsWriteRefused(err) {
			t.Fatalf("%v", err)
		}
	}
}

// The catalog declares actions on the Cluster and OSD types only where changes are on, and a change goes through the
// SDK's dispatch with its pinned revision as a host sends it.
func TestTheCatalogAndTheDispatchFollowTheOptIn(t *testing.T) {
	// The accepted risks are offered on every connection; the changes only with the opt-in.
	declares := func(h *harness) bool {
		for _, typ := range []string{typeCluster, typeOSD} {
			ds, err := h.provider.GetActions(context.Background(), resource.AccessRoute{Connection: "full"}, typ)
			if err != nil {
				t.Fatal(err)
			}
			if len(changeIDs(ds)) > 0 {
				return true
			}
		}
		return false
	}
	off, _, _ := startWrites(t, strings.NewReplacer("changes: true, ", "", ", change_user: rw", "").Replace(changesFile))
	if declares(off) {
		t.Fatal("a connection without the opt-in declares actions")
	}
	h, w, s := startWrites(t, changesFile)
	if !declares(h) {
		t.Fatal("no actions declared")
	}
	h.client.Announce(resource.FeatureActionPreview, resource.FeatureActionRevision, resource.FeatureActionReversedBy)
	ctx, _ := h.pinned(context.Background(), t, "full")
	req := changeReq(t, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	p, err := h.client.PreviewAction(ctx, req)
	if err != nil || p.Revision == "" {
		t.Fatalf("%+v %v", p, err)
	}
	req.ExpectedRevision = &p.Revision
	if _, err := h.client.Action(ctx, req); err != nil || len(w.writes) != 1 {
		t.Fatalf("%v, %d writes", err, len(w.writes))
	}
}

// setOSD changes OSDs of the OSD map: in, up and uuid as given (nil keeps them).
func setOSD(w *cephWrites, ids []int, in, up *bool, uuid string) {
	w.edit(func(d map[string]any) {
		for _, o := range d["osds"].([]any) {
			m := o.(map[string]any)
			if !slices.Contains(ids, int(m["osd"].(float64))) {
				continue
			}
			if in != nil {
				m["in"], m["weight"] = map[bool]int{true: 1, false: 0}[*in], map[bool]int{true: 1, false: 0}[*in]
			}
			if up != nil {
				m["up"] = map[bool]int{true: 1, false: 0}[*up]
			}
			if uuid != "" {
				m["uuid"] = uuid
			}
		}
	})
	// The tree says the same.
	var tree map[string]any
	_ = json.Unmarshal(w.File("osd_tree.json"), &tree)
	for _, n := range tree["nodes"].([]any) {
		m := n.(map[string]any)
		if id := int(m["id"].(float64)); id < 0 || !slices.Contains(ids, id) {
			continue
		}
		if in != nil {
			m["reweight"] = map[bool]int{true: 1, false: 0}[*in]
		}
		if up != nil {
			m["status"] = map[bool]string{true: "up", false: "down"}[*up]
		}
	}
	raw, _ := json.Marshal(tree)
	w.Set("osd_tree.json", raw)
}

func osdIDs(ids ...int) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// osd.9 out as well as osd.8, for an in of both.
func twoOut(w *cephWrites) { setOSD(w, []int{9}, new(false), nil, "") }

// A revision is of one change: the dry run of one action and its parameters never passes a run of another. The out of
// an OSD record is the cluster's out of that OSD, and has its revision.
func TestTheRevisionIsOfTheRequest(t *testing.T) {
	_, _, s := startWrites(t, changesFile, twoOut)
	reqs := []changeRequest{
		{action: actionSetFlag, flag: cephcmd.FlagNoScrub}, {action: actionSetFlag, flag: cephcmd.FlagNoRebalance},
		{action: actionUnsetFlag, flag: cephcmd.FlagNoScrub}, {action: actionUnsetFlag, flag: cephcmd.FlagNoOut},
		{action: actionOutOSDs, osds: []int32{1}}, {action: actionOutOSDs, osds: []int32{1, 4}},
		{action: actionInOSDs, osds: []int32{1}}, {action: actionInOSDs, osds: []int32{8}}, {action: actionInOSDs, osds: []int32{8, 9}},
		{action: actionRemoveLeftover},
	}
	seen := map[string]string{}
	for _, r := range reqs {
		pl, _, err := s.planChange(context.Background(), r)
		if err != nil {
			t.Fatal(err)
		}
		if other, dup := seen[pl.revision]; dup {
			t.Errorf("%s and %s have the revision %s", other, r.requestKey(), pl.revision)
		}
		seen[pl.revision] = r.requestKey()
	}
	record, err := readChange(resource.ActionRequest{Action: actionOSDOut, Reference: resource.ResourceReference{Address: resource.ResourceAddress{ID: "osd.1"}}, Input: mustValue(t, map[string]any{})})
	if err != nil {
		t.Fatal(err)
	}
	a, _, _ := s.planChange(context.Background(), record)
	b, _, _ := s.planChange(context.Background(), changeRequest{action: actionOutOSDs, osds: []int32{1}})
	if a.revision != b.revision {
		t.Fatalf("the out of the record osd.1 is %s, the cluster's out of osd.1 %s", a.revision, b.revision)
	}
}

func TestARevisionDoesNotPassAnotherChange(t *testing.T) {
	h, w, s := startWrites(t, changesFile, twoOut)
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8)})
	if p.Revision == "" {
		t.Fatalf("%+v", p)
	}
	for _, other := range []struct {
		action string
		input  map[string]any
	}{{actionInOSDs, map[string]any{"osds": osdIDs(8, 9)}}, {actionInOSDs, map[string]any{"osds": osdIDs(9)}}, {actionSetFlag, map[string]any{"flag": "noscrub"}}, {actionUnsetFlag, map[string]any{"flag": "noout"}}} {
		_, err := run(t, h, s, other.action, other.input, p.Revision)
		if !resource.IsWriteRefused(err) || codeOf(err) != "CONFLICT" || !strings.Contains(fmt.Sprint(err), "another change") {
			t.Errorf("%s %v: %v", other.action, other.input, err)
		}
	}
	if w.sent != 0 {
		t.Fatalf("%d writes sent", w.sent)
	}
	if out, err := run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8)}, p.Revision); err != nil || out["outcome"] != "done" {
		t.Fatalf("%v %v", out, err)
	}
}

// The opt-in is read from the file before each offer, dry run and run: removed, or with another change user, or in a
// file that cannot be read, it stops a connection that runs already.
func TestTheOptInIsReadBeforeEachChange(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	ctx := context.Background()
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(h.ceph, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, change := range map[string]func(){
		"removed":     func() { write(strings.Replace(changesFile, "changes: true, ", "", 1)) },
		"other user":  func() { write(strings.Replace(changesFile, "change_user: rw", "change_user: admin2", 1)) },
		"no user":     func() { write(strings.Replace(changesFile, ", change_user: rw", "", 1)) },
		"not parsed":  func() { write("clusters: [") },
		"gone":        func() { _ = os.Remove(h.ceph) },
		"not in file": func() { write(strings.Replace(changesFile, "id: full", "id: other", 1)) },
	} {
		change()
		ds, err := h.provider.GetActions(ctx, resource.AccessRoute{Connection: "full"}, typeCluster)
		if err != nil || len(changeIDs(ds)) != 0 {
			t.Errorf("%s: offers %v (%v)", name, actionIDs(ds), err)
		}
		req := changeReq(t, s, actionSetFlag, map[string]any{"flag": "noscrub"})
		if _, err := h.provider.previewChange(ctx, s, req); codeOf(err) != "FORBIDDEN" {
			t.Errorf("%s: preview %v", name, err)
		}
		if _, err := h.provider.planChangeAction(ctx, s, resource.ActionRequest{Action: actionPlanChange, Input: mustValue(t, map[string]any{"action": actionSetFlag, "flag": "noscrub"})}); codeOf(err) != "FORBIDDEN" {
			t.Errorf("%s: plan %v", name, err)
		}
		if _, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision); !resource.IsWriteRefused(err) || codeOf(err) != "FORBIDDEN" || !strings.Contains(fmt.Sprint(err), "Nothing was changed") {
			t.Errorf("%s: run %v", name, err)
		}
	}
	if w.sent != 0 {
		t.Fatalf("%d writes sent", w.sent)
	}
	write(changesFile)
	if out, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision); err != nil || out["outcome"] != "done" {
		t.Fatalf("back on: %v %v", out, err)
	}
}

// An OSD made again under its id between the dry run and the run has another uuid: the run is refused. The OSD
// record's incarnation is its uuid, so a record of the OSD before is refused too.
func TestAnOSDMadeAgainIsNotTheOneReviewed(t *testing.T) {
	const was, now = "7d0f6a0e-1111-4c4c-8d8d-000000000008", "7d0f6a0e-2222-4c4c-8d8d-000000000008"
	h, w, s := startWrites(t, changesFile, func(w *cephWrites) { setOSD(w, []int{8}, nil, nil, was) })
	snap, _ := s.current()
	entries, err := buildOSDs(snap)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(entries, func(e entry) bool { return e.ID == "osd.8" })
	if i < 0 || entries[i].Incarnation != was || entries[slices.IndexFunc(entries, func(e entry) bool { return e.ID == "osd.0" })].Incarnation != "" {
		t.Fatalf("incarnations: %+v", entries[i])
	}
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8)})
	setOSD(w, []int{8}, nil, nil, now)
	// A dry run of the cluster as it is now: the refusal of the old revision still says what differs from its dry run.
	previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8)})
	_, err = run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8)}, p.Revision)
	if !resource.IsWriteRefused(err) || codeOf(err) != "CONFLICT" || !strings.Contains(fmt.Sprint(err), "uuid="+was) || w.sent != 0 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
	waitFor(t, s, func(snap *cluster.Snapshot) bool {
		return slices.ContainsFunc(snap.OSDs, func(o cluster.OSD) bool { return o.ID == 8 && o.UUID == now })
	})
	old := was
	req := resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionOSDIn, Input: mustValue(t, map[string]any{}),
		Reference: resource.ResourceReference{Address: resource.ResourceAddress{Provider: providerID, Authority: "authority", Type: typeOSD, Scope: []resource.ScopeEntry{}, ID: "osd.8"}, Incarnation: &old}}
	if _, err := h.provider.previewChange(context.Background(), s, req); codeOf(err) != "CONFLICT" {
		t.Fatalf("record of the OSD before: %v", err)
	}
}

// The monitors take part of an out or an in of several OSDs: the outcome is a partial one and names each OSD.
func TestAPartialChangeNamesEachOSD(t *testing.T) {
	h, w, s := startWrites(t, changesFile, twoOut)
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)})
	w.only = []int{9}
	_, err := run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)}, p.Revision)
	if codeOf(err) != "PARTIAL_RESULT" || resource.IsWriteRefused(err) || !strings.Contains(fmt.Sprint(err), "osd.8 is out") || !strings.Contains(fmt.Sprint(err), "osd.9 is in") {
		t.Fatalf("%v", err)
	}
}

// An in or an out of several OSDs goes one OSD at a time. A change by somebody else after the first stops the rest, and
// the outcome says which OSDs went and which did not, and why.
func TestAChangeOfSeveralOSDsStopsAtAChangeBySomebodyElse(t *testing.T) {
	h, w, s := startWrites(t, changesFile, twoOut)
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)})
	w.before = func(r *cephWrites) {
		if r.sent == 1 {
			r.edit(func(dump map[string]any) { dump["flags_set"] = append(dump["flags_set"].([]any), "noscrub") })
		}
	}
	_, err := run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)}, p.Revision)
	noNothing(t, err)
	for _, words := range []string{"osd.8 is in", "osd.9 is out", "It was sent one OSD at a time: osd.8 went, and osd.9 not, because the change gate refused it (The OSD map changed after osd.8 went in, besides this change"} {
		if !strings.Contains(fmt.Sprint(err), words) {
			t.Errorf("%q does not say %q", err, words)
		}
	}
	if codeOf(err) != "PARTIAL_RESULT" || resource.IsWriteRefused(err) || w.sent != 1 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

// Texts of a person's review: norecover stops backfill too; an in waits while a flag holds data back, and an OSD that is
// down takes nothing; a device that Ceph predicts to fail is named.
func TestTheWordsOfFlagsAndIns(t *testing.T) {
	h, _, s := startWrites(t, changesFile, twoOut, func(w *cephWrites) {
		var devs []map[string]any
		_ = json.Unmarshal(w.File("device_ls.json"), &devs)
		devs[0]["daemons"], devs[0]["life_expectancy_min"], devs[0]["life_expectancy_max"] = []string{"osd.8"}, "2027-01-01", "2027-03-01"
		raw, _ := json.Marshal(devs)
		w.Set("device_ls.json", raw)
		setOSD(w, []int{9}, nil, new(false), "")
	})
	if p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "norecover"}); !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "Recovery and backfill stop: no data moves") }) {
		t.Fatalf("%+v", p.Warnings)
	}
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)})
	for _, want := range []string{"placement groups (about: the mean group of each pool; at most: the real use of the OSDs the data leaves, which decides the fill) back to osd.8.",
		"osd.9 is down: data moves to it once it starts.", "device FIXTURE_MODEL_SN", "of osd.8 to fail"} {
		if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, want) }) {
			t.Errorf("no %q in %q", want, p.Warnings)
		}
	}
	if !slices.Equal(p.Changes, []sdkaction.Change{{Path: "/osds/osd.8/in", Op: sdkaction.ChangeReplace, Before: "false", After: "true"}, {Path: "/osds/osd.9/in", Op: sdkaction.ChangeReplace, Before: "false", After: "true"}}) {
		t.Errorf("changes %+v", p.Changes)
	}
	if p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(9)}); !slices.Contains(p.Warnings, "Nothing moves to osd.9 now: it is down, and data moves to it once it starts.") ||
		slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "back to osd.9") }) {
		t.Errorf("in of a down OSD: %q", p.Warnings)
	}
	h, _, s = startWrites(t, changesFile, func(w *cephWrites) { w.edit(func(d map[string]any) { d["flags_set"] = []any{"noout", "norebalance"} }) })
	p = previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8)})
	if p.Revision == "" {
		t.Fatalf("%+v", p)
	}
	out, err := run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8)}, p.Revision)
	if err != nil || out["outcome"] != "done" || !strings.Contains(out["message"].(string), "Data waits until the flags are cleared: norebalance holds back data that is only misplaced") {
		t.Fatalf("%v %v", out, err)
	}
}

// Clearing noout while OSDs are down lets Ceph mark them out: the dry run says about and at most, and refuses when the
// upper estimate fills an OSD to backfillfull, as for an out.
func TestClearingNoOutJudgesTheFillAsAnOut(t *testing.T) {
	h, _, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"})
	if len(p.Blockers) != 0 || !slices.ContainsFunc(p.Warnings, func(w string) bool {
		return strings.Contains(w, "Ceph marks 2 of them out") && strings.Contains(w, ", at most ")
	}) {
		t.Fatalf("%+v", p)
	}
	h, _, s = startWrites(t, changesFile, func(w *cephWrites) {
		w.edit(func(d map[string]any) { d["nearfull_ratio"], d["backfillfull_ratio"], d["full_ratio"] = 0.5, 0.6, 0.95 })
	})
	p = previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"})
	if p.Revision != "" || !slices.ContainsFunc(p.Blockers, func(b string) bool { return strings.Contains(b, "(backfillfull): backfill stops there") }) {
		t.Fatalf("%+v", p)
	}
}

// maxFill is the fullest OSD that receives data in the out of ids by the dry run, in percent.
func maxFill(t *testing.T, s *session, ids ...int32) float64 {
	t.Helper()
	pl, _, err := s.planChange(context.Background(), changeRequest{action: actionOutOSDs, osds: ids})
	if err != nil {
		t.Fatal(err)
	}
	most := 0.0
	for _, f := range pl.detail.(*analysis.OSDChange).Fills {
		if f.After > f.Before {
			most = max(most, f.After)
		}
	}
	return most
}

// Two computers are not serialised: somebody marks osd.30 out between the read before and the write of an out of
// osd.11. The change is done, and the answer judges the two together on the cluster as it was, says that the cluster
// changed meanwhile, and gives the way back.
func TestAChangeBySomebodyElseMeanwhileIsJudgedWithIt(t *testing.T) {
	low := func(w *cephWrites) {
		w.edit(func(d map[string]any) {
			d["nearfull_ratio"], d["backfillfull_ratio"], d["full_ratio"] = 0.01, 0.98, 0.99
		})
	}
	_, _, s := startWrites(t, changesFile, low)
	alone, both := maxFill(t, s, 11), maxFill(t, s, 11, 30)
	if both <= alone {
		t.Fatalf("the pair fills no more: %.2f %.2f", alone, both)
	}
	between := (alone + both) / 200
	h, w, s := startWrites(t, changesFile, func(w *cephWrites) {
		w.edit(func(d map[string]any) {
			d["nearfull_ratio"], d["backfillfull_ratio"], d["full_ratio"] = 0.01, between, 0.99
		})
	}, settled)
	simpleRules(w)
	p := previewOf(t, h, s, actionOutOSDs, map[string]any{"osds": osdIDs(11)})
	if len(p.Blockers) != 0 {
		t.Fatalf("%+v", p)
	}
	w.before = func(r *cephWrites) { r.before = nil; setOSD(r, []int{30}, new(false), nil, "") }
	out, err := run(t, h, s, actionOutOSDs, map[string]any{"osds": osdIDs(11)}, p.Revision)
	if err != nil || out["outcome"] != "done" {
		t.Fatalf("%v %v", out, err)
	}
	msg := out["message"].(string)
	meanwhile, _ := out["meanwhile"].([]any)
	if len(meanwhile) == 0 || !strings.Contains(msg, "The cluster changed meanwhile") || !strings.Contains(msg, "osd.30") ||
		!strings.Contains(msg, "(backfillfull)") || !strings.Contains(msg, "ceph osd in 11") {
		t.Fatalf("%q %v", msg, meanwhile)
	}
}

// settled makes the status of the fixture say that no data moves: every placement group active+clean. The change gate
// refuses an out while an OSD is out and data still moves, as it does on the fixture as recorded.
func settled(w *cephWrites) {
	var status map[string]any
	_ = json.Unmarshal(w.File("status.json"), &status)
	pg := status["pgmap"].(map[string]any)
	for _, k := range []string{"degraded_objects", "degraded_total", "degraded_ratio", "inactive_pgs_ratio"} {
		delete(pg, k)
	}
	pg["pgs_by_state"] = []any{map[string]any{"state_name": "active+clean", "count": pg["num_pgs"]}}
	raw, _ := json.Marshal(status)
	w.Set("status.json", raw)
}

// simpleRules gives every CRUSH rule of the fixture the steps of rep_host, once the connection has read the map: the
// change gate refuses an out on a rule it does not compute (hybrid, two_step_firstn), and the snapshot keeps the
// rules as recorded.
func simpleRules(w *cephWrites) {
	var crush map[string]any
	_ = json.Unmarshal(w.File("osd_crush_dump.json"), &crush)
	rules := crush["rules"].([]any)
	steps := rules[0].(map[string]any)["steps"]
	for _, r := range rules {
		r.(map[string]any)["steps"] = steps
	}
	raw, _ := json.Marshal(crush)
	w.Set("osd_crush_dump.json", raw)
}

// A write whose read afterwards timed out says so, not "cancelled", and says what Ceph answered.
func TestATimeoutAfterTheWriteSaysWhatCephSaid(t *testing.T) {
	pl := &plan{req: changeRequest{action: actionUnsetFlag, flag: cephcmd.FlagNoOut}, kind: pinFlags}
	aerr := fmt.Errorf("osd dump: %w", context.DeadlineExceeded)
	_, err := judgeOutcome(context.Background(), pl, facts{}, nil, 1, []string{"noout is unset"}, nil, nil, aerr)
	msg := fmt.Sprint(err)
	if codeOf(err) != "UNAVAILABLE" || strings.Contains(msg, "cancelled") || !strings.Contains(msg, "no answer came within the time limit") || !strings.Contains(msg, "Ceph said: noout is unset") {
		t.Fatalf("%s", msg)
	}
}

// Right after a change of its own the connection waits for the read that shows it: the next dry run and run of the
// undo are of the cluster as it is, not refused as a conflict.
func TestTheUndoRightAfterAChangeRuns(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	if out, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision); err != nil || out["outcome"] != "done" {
		t.Fatalf("%v %v", out, err)
	}
	p = previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noscrub"})
	if len(p.Blockers) != 0 || !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.HasPrefix(w, "noscrub is set, ") }) {
		t.Fatalf("%+v", p)
	}
	if out, err := run(t, h, s, actionUnsetFlag, map[string]any{"flag": "noscrub"}, p.Revision); err != nil || out["outcome"] != "done" || len(w.writes) != 2 {
		t.Fatalf("%v %v", out, err)
	}
}

// An out says which flag holds its data back, before it runs.
func TestAnOutSaysTheFlagsThatHoldItsDataBack(t *testing.T) {
	h, _, s := startWrites(t, changesFile, func(w *cephWrites) { w.edit(func(d map[string]any) { d["flags_set"] = []any{"noout", "norebalance"} }) })
	p := previewOf(t, h, s, actionOutOSDs, map[string]any{"osds": osdIDs(11)})
	if !slices.Contains(p.Warnings, "norebalance is set: norebalance holds back data that is only misplaced until it is cleared.") {
		t.Fatalf("%q", p.Warnings)
	}
}

// The opt-in is read again before each change: a cluster file that no longer says changes: true, and is otherwise the
// same (the change user is the user), stops the next change before anything is sent.
func TestAChangeStopsWhenTheFileNoLongerOptsIn(t *testing.T) {
	file := strings.Replace(changesFile, ", change_user: rw", "", 1)
	h, w, s := startWrites(t, file)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	if err := os.WriteFile(h.ceph, []byte(strings.Replace(file, "changes: true, ", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision)
	if codeOf(err) != "FORBIDDEN" || !strings.Contains(fmt.Sprint(err), "no longer says changes: true") || w.sent != 0 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

// The outcome says what its way back does not do: noout set again leaves out what Ceph marked out, and an out right
// after an in waits a minute.
func TestTheOutcomeSaysWhatTheWayBackDoesNot(t *testing.T) {
	if m := doneMessage(&plan{req: changeRequest{action: actionUnsetFlag, flag: cephcmd.FlagNoOut}}, nil); !strings.Contains(m, "does not bring back in an OSD that Ceph marked out") {
		t.Errorf("noout: %s", m)
	}
	if m := doneMessage(&plan{req: changeRequest{action: actionInOSDs, osds: []int32{3}}}, nil); !strings.Contains(m, "waits a minute after this in") {
		t.Errorf("in: %s", m)
	}
}

// A command of an in of several OSDs whose answer was lost is not called not sent: the outcome says it was sent and
// what the read afterwards shows of it, and names the rest that was not sent.
func TestALostAnswerInTheMiddleSaysWhatTheReadShows(t *testing.T) {
	h, w, s := startWrites(t, changesFile, twoOut, func(w *cephWrites) { setOSD(w, []int{10}, new(false), nil, "") })
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9, 10)})
	w.before = func(r *cephWrites) { r.cutPost = r.sent == 2 }
	_, err := run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9, 10)}, p.Revision)
	noNothing(t, err)
	msg := fmt.Sprint(err)
	for _, words := range []string{"osd.8 went", "osd.9 was sent, but its answer was lost: the read afterwards shows it in", "osd.10 not, because the answer of osd.9 was lost"} {
		if !strings.Contains(msg, words) {
			t.Errorf("%q does not say %q", msg, words)
		}
	}
	if codeOf(err) != "PARTIAL_RESULT" || strings.Contains(msg, "osd.9 not") || w.sent != 2 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

// The opt-in is read again before each OSD of a change of several, as the kill switch is: removed after the first,
// the rest is not sent.
func TestTheOptInIsReadBeforeEachOSD(t *testing.T) {
	h, w, s := startWrites(t, changesFile, twoOut)
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)})
	w.before = func(r *cephWrites) {
		if r.sent == 1 {
			_ = os.WriteFile(h.ceph, []byte(strings.NewReplacer("changes: true, ", "", ", change_user: rw", "").Replace(changesFile)), 0o600)
		}
	}
	_, err := run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)}, p.Revision)
	noNothing(t, err)
	if codeOf(err) != "PARTIAL_RESULT" || !strings.Contains(fmt.Sprint(err), "osd.9 not, because the change gate refused it (") ||
		!strings.Contains(fmt.Sprint(err), "no longer says changes: true") || w.sent != 1 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

// The answer of the first OSD is lost and the command did not arrive: the outcome is not known for that OSD only, and
// says that the rest was not sent, not that it can still arrive.
func TestALostAnswerOnTheFirstOSDSaysWhatCanStillArrive(t *testing.T) {
	h, w, s := startWrites(t, changesFile, twoOut)
	p := previewOf(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)})
	w.cutPre = true
	_, err := run(t, h, s, actionInOSDs, map[string]any{"osds": osdIDs(8, 9)}, p.Revision)
	noNothing(t, err)
	msg := fmt.Sprint(err)
	for _, words := range []string{"osd.8 was sent, but its answer was lost: the read afterwards shows it out", "osd.9 not, because the answer of osd.8 was lost", "The command of osd.8 can still arrive"} {
		if !strings.Contains(msg, words) {
			t.Errorf("%q does not say %q", msg, words)
		}
	}
	if codeOf(err) != "UNAVAILABLE" || strings.Contains(msg, "osd.9 can") || strings.Contains(msg, "A command that was sent can still arrive") || w.sent != 1 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

// noNothing fails when an answer of a change that went in part, or whose outcome is not known, says that nothing was
// changed or sent: also not inside a reason of the gate that it quotes.
func noNothing(t *testing.T, err error) {
	t.Helper()
	if msg := fmt.Sprint(err); strings.Contains(msg, "Nothing was changed") || strings.Contains(msg, "Nothing was sent") {
		t.Errorf("an answer of a change that went in part says nothing went: %s", msg)
	}
}

// Several processes set flags at the same moment, and together leave more protections off than the limits allow: the
// answer says so first, names the flags, the one this change set, and how to clear it. Nothing is cleared on its own,
// and the other flags are in the window.
func TestFlagsSetTogetherPastTheLimitAreToldFirst(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"})
	w.before = func(r *cephWrites) {
		r.edit(func(d map[string]any) { d["flags_set"] = []any{"nobackfill", "noout"} })
	}
	out, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"}, p.Revision)
	if err != nil {
		t.Fatal(err)
	}
	msg := fmt.Sprint(out["message"])
	for _, words := range []string{"The flags are now over the change limits: 3 of noout, norebalance, nobackfill and norecover are set at once (noout, norebalance, nobackfill)",
		"This change set norebalance", "Clear nobackfill (ceph osd unset nobackfill)", "the flags were [noout], now [nobackfill,noout,norebalance]"} {
		if !strings.Contains(msg, words) {
			t.Errorf("%q does not say %q", msg, words)
		}
	}
	if !strings.HasPrefix(msg, "The flags are now over the change limits") || len(out["meanwhile"].([]any)) == 0 || len(w.writes) != 1 {
		t.Fatalf("%v, %d writes", out, len(w.writes))
	}
	// The way back is the clearing that the message names, not the clear of this change's own flag.
	if u, _ := out["undo"].(map[string]any); u == nil || u["action"] != actionUnsetFlag || u["input"].(map[string]any)["flag"] != "nobackfill" || u["text"] != "ceph osd unset nobackfill" {
		t.Fatalf("undo %v", out["undo"])
	}
	// Two flags to clear: the way back is the text alone, and no undo is offered.
	h, w, s = startWrites(t, changesFile)
	p = previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"})
	w.before = func(r *cephWrites) {
		r.edit(func(d map[string]any) { d["flags_set"] = []any{"nobackfill", "noout", "norecover"} })
	}
	out, err = run(t, h, s, actionSetFlag, map[string]any{"flag": "norebalance"}, p.Revision)
	if err != nil || !strings.Contains(fmt.Sprint(out["message"]), "Clear norebalance, then noout") {
		t.Fatalf("%v %v", out, err)
	}
	if _, ok := out["undo"]; ok && out["undo"] != nil {
		t.Fatalf("an undo of one command for a way back of two: %v", out["undo"])
	}
}

// The opt-in is read once more right before the runner takes the vector of the ticket, for every write.
func TestTheOptInIsReadRightBeforeTheVectorIsTaken(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	w.beforeArgv = func() {
		_ = os.WriteFile(h.ceph, []byte(strings.NewReplacer("changes: true, ", "", ", change_user: rw", "").Replace(changesFile)), 0o600)
	}
	_, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision)
	if !resource.IsWriteRefused(err) || !strings.Contains(fmt.Sprint(err), "no longer says changes: true") || w.sent != 0 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

// Right after somebody else changed the OSD map, the status says a newer map than the snapshot holds: the dry run and
// the run wait for the read of the new map (a short while), and both judge the same fresh data, instead of a dry run
// on the old map and a run refused as not current.
func TestADryRunAndARunWaitForTheMapThatTheStatusAnnounces(t *testing.T) {
	h, w, s := startWrites(t, changesFile, settled)
	var slow atomic.Bool
	w.SetHook(func(ctx context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdOSDDump && slow.Load() {
			// The new map comes a moment after the status says it.
			time.Sleep(1500 * time.Millisecond)
		}
		return cephcmd.Output{}, nil, false
	})
	slow.Store(true)
	w.edit(func(d map[string]any) { d["flags_set"] = []any{"noout", "noscrub"} })
	waitFor(t, s, func(snap *cluster.Snapshot) bool {
		st := snap.Part(cluster.PartOSDMap)
		return st.State == cluster.StateStale && st.Cause == cluster.CauseChanged
	})
	slow.Store(false)
	start := time.Now()
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "nodeep-scrub"})
	if len(p.Blockers) != 0 || p.Revision == "" {
		t.Fatalf("%+v", p.Blockers)
	}
	// It asked for the read: the refresh of its own would come only after its gap of at least 10 s.
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the dry run waited %s for the map", took)
	}
	if out, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "nodeep-scrub"}, p.Revision); err != nil || out["outcome"] != "done" {
		t.Fatalf("%v %v", out, err)
	}
}

// dumpOf is an OSD map with the flags given and the OSDs 0 to 7, of which the first down are down and in.
func dumpOf(flags []string, down int) *cephcmd.OSDDumpReport {
	d := &cephcmd.OSDDumpReport{Flags: flags}
	for id := range int32(8) {
		d.OSDs = append(d.OSDs, cephcmd.OSDState{ID: id, Up: int(id) >= down, In: true, State: []string{"exists"}})
	}
	return d
}

// After a change the flags may be over the limits (several processes, or flags set long before). The answer names
// only a way out that ends it and that the gate allows: the change's own flag when clearing it is enough, otherwise
// another, or two in order; never noout while too many OSDs are down and in.
func TestTheWayOutOfAFlagBreachEndsIt(t *testing.T) {
	set := func(f cephcmd.Flag) *plan { return &plan{req: changeRequest{action: actionSetFlag, flag: f}} }
	for name, c := range map[string]struct {
		pl          *plan
		flags       []string
		down        int
		want, wrong string
	}{
		"own flag does not count":    {set(cephcmd.FlagNoScrub), []string{"nobackfill", "noout", "norebalance", "noscrub"}, 0, "Clear nobackfill (ceph osd unset nobackfill)", "unset noscrub"},
		"own flag does not end it":   {set(cephcmd.FlagNoRebalance), []string{"nobackfill", "noout", "norebalance"}, 0, "Clear nobackfill (ceph osd unset nobackfill)", "unset norebalance"},
		"own flag ends it":           {set(cephcmd.FlagNoBackfill), []string{"nobackfill", "noout", "norebalance"}, 0, "Clear nobackfill (ceph osd unset nobackfill)", "unset noout"},
		"all four":                   {set(cephcmd.FlagNoRecover), []string{"nobackfill", "noout", "norebalance", "norecover"}, 0, "Clear norecover, then nobackfill (ceph osd unset norecover; ceph osd unset nobackfill)", "unset noout"},
		"only noout alone":           {set(cephcmd.FlagNoRecover), []string{"nobackfill", "noout", "norecover"}, 0, "Clear noout (ceph osd unset noout)", ", then"},
		"noout refused by the gate":  {set(cephcmd.FlagNoRecover), []string{"nobackfill", "noout", "norecover"}, 5, "Clear norecover, then nobackfill (ceph osd unset norecover; ceph osd unset nobackfill)", "unset noout"},
		"after an unset of somebody": {&plan{req: changeRequest{action: actionUnsetFlag, flag: cephcmd.FlagNoScrub}}, []string{"nobackfill", "noout", "norebalance"}, 0, "This change cleared noscrub.", "unset norebalance"},
	} {
		got := flagsBreach(c.pl, dumpOf(c.flags, c.down))
		if !strings.HasPrefix(got, "The flags are now over the change limits: ") || !strings.Contains(got, c.want) || strings.Contains(got, c.wrong) || strings.Contains(got, "somebody else") {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := flagsBreach(&plan{req: changeRequest{action: actionOutOSDs}}, dumpOf([]string{"noout", "norebalance"}, 0)); got != "" {
		t.Errorf("within the limits: %s", got)
	}
}

// The breach is told also when the outcome is not known, and after an unset; when the read afterwards fails, the answer
// says that the flags could not be checked.
func TestAFlagBreachIsToldWhateverTheOutcome(t *testing.T) {
	others := func(r *cephWrites) {
		r.edit(func(d map[string]any) { d["flags_set"] = append(d["flags_set"].([]any), "nobackfill", "norebalance") })
	}
	// Not known: the command did not arrive, and the answer was lost.
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	w.cutPre, w.before = true, others
	_, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision)
	if codeOf(err) != "UNAVAILABLE" || !strings.Contains(fmt.Sprint(err), "The flags are now over the change limits") {
		t.Errorf("not known: %v", err)
	}
	// An unset.
	h, w, s = startWrites(t, changesFile, func(w *cephWrites) {
		w.edit(func(d map[string]any) { d["flags_set"] = []any{"noout", "noscrub"} })
	})
	p = previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noscrub"})
	w.before = others
	if out, err := run(t, h, s, actionUnsetFlag, map[string]any{"flag": "noscrub"}, p.Revision); err != nil || !strings.HasPrefix(fmt.Sprint(out["message"]), "The flags are now over the change limits") {
		t.Errorf("unset: %v %v", out, err)
	}
	// The read afterwards fails.
	h, w, s = startWrites(t, changesFile)
	p = previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	w.deaf = true
	if _, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision); !strings.Contains(fmt.Sprint(err), "The flags could not be checked afterwards") {
		t.Errorf("no read: %v", err)
	}
}

// A dry run that waited for the snapshot of the last change of this connection and did not get it (the node went away)
// says why it has no revision, in the text of its blockers.
func TestADryRunThatDoesNotSeeTheLastChangeSaysSo(t *testing.T) {
	h, _, s := startWrites(t, changesFile)
	was := freshWait
	freshWait = 300 * time.Millisecond
	t.Cleanup(func() { freshWait = was })
	s.wrote.Store(1 << 30)
	p, err := h.provider.previewChange(context.Background(), s, changeReq(t, s, actionSetFlag, map[string]any{"flag": "noscrub"}))
	if err != nil {
		t.Fatal(err)
	}
	if p.Revision != "" || !strings.Contains(strings.Join(p.Blockers, " "), "does not show your last change yet") {
		t.Fatalf("revision %q, blockers %q", p.Revision, p.Blockers)
	}
}

// The note that a dry run does not see the last change is for the dry run only: a run goes on as it did, with its revision
// compared to the cluster.
func TestARunIsNotRefusedForAnUnseenLastChange(t *testing.T) {
	h, _, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	was := freshWait
	freshWait = 300 * time.Millisecond
	t.Cleanup(func() { freshWait = was })
	s.wrote.Store(1 << 30)
	if out, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, p.Revision); err != nil || out["outcome"] != "done" {
		t.Fatalf("%v %v", out, err)
	}
}
