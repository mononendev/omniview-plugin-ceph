package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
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
	refuse  bool // Ceph answers EACCES
	cutPre  bool // the connection is lost before the command reaches the monitors
	cutPost bool // the command is applied, and the connection is lost before the answer
	deaf    bool // after a write, nothing answers any more
	gone    bool
	// before runs right before a write is applied: another person changes the cluster.
	before func(r *cephWrites)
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
	// status says the new epoch, so that the connection reads the map again.
	var status map[string]any
	_ = json.Unmarshal(r.File("status.json"), &status)
	status["osdmap"].(map[string]any)["epoch"] = dump["epoch"]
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

func (r *cephWrites) Run(ctx context.Context, argv []string, limits cephcmd.Limits) (cephcmd.Output, error) {
	spec, args, change := isChange(argv)
	r.mu.Lock()
	if r.gone {
		r.mu.Unlock()
		return cephcmd.Output{}, fmt.Errorf("the host is gone: %w", cephcmd.ErrTransport)
	}
	if !change {
		r.mu.Unlock()
		return r.Runner.Run(ctx, argv, limits)
	}
	defer r.mu.Unlock()
	r.sent++
	r.gone = r.deaf
	if r.before != nil {
		r.before(r)
	}
	switch {
	case r.cutPre:
		return cephcmd.Output{}, fmt.Errorf("connection lost: %w", cephcmd.ErrTransport)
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

// startWrites starts the connection "full" on a cluster that takes changes.
func startWrites(t *testing.T, file string) (*harness, *cephWrites, *session) {
	t.Helper()
	h := newHarnessOpts(t, harnessOptions{Ceph: file})
	w := newCephWrites(t)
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
		if len(ds) != 0 {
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
	if got := actionIDs(cl); !slices.Equal(got, []string{actionSetFlag, actionUnsetFlag, actionOutOSDs, actionInOSDs, actionRemoveLeftover}) {
		t.Fatalf("cluster actions %v", got)
	}
	all := append(cl, osd...)
	if err := sdkaction.ValidateAuthoredCatalog(all); err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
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
	if !resource.IsWriteRefused(err) || codeOf(err) != "PERMISSION_DENIED" || !strings.Contains(fmt.Sprint(err), "EACCES") {
		t.Fatalf("%v", err)
	}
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
	p = previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "norecover"})
	if _, err = run(t, h, s, actionSetFlag, map[string]any{"flag": "norecover"}, p.Revision); resource.IsWriteRefused(err) || codeOf(err) != "UNAVAILABLE" {
		t.Fatalf("%v", err)
	}
	// Nothing answers after the write: not known.
	w.cutPre, w.deaf = false, true
	p = previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "nobackfill"})
	if _, err = run(t, h, s, actionSetFlag, map[string]any{"flag": "nobackfill"}, p.Revision); resource.IsWriteRefused(err) || !strings.Contains(fmt.Sprint(err), "not known") {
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
	declares := func(h *harness) bool {
		catalog, err := h.provider.catalog(context.Background(), resource.CatalogRequest{Route: resource.AccessRoute{Connection: "full"}})
		if err != nil {
			t.Fatal(err)
		}
		for _, ty := range catalog.Types {
			for _, c := range ty.Capabilities {
				if c.Operation == resource.OperationAction {
					return true
				}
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
