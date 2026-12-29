package analysis

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

var acceptDay = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

// analysed is the snapshot of r and its analysis.
func analysed(t *testing.T, r *cephcmdtest.Runner) (*cluster.Snapshot, *Report) {
	t.Helper()
	snap := snapshotOf(t, r, designFSID)
	rep, err := Analyze(context.Background(), snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return snap, rep
}

func designRunner(t *testing.T, devs []dev, pools []map[string]any, rules []map[string]any) *cephcmdtest.Runner {
	t.Helper()
	if devs == nil {
		devs = designCase()
	}
	if pools == nil {
		pools = designPools()
	}
	if rules == nil {
		rules = designRules()
	}
	return buildCluster(t, devs, pools, rules)
}

func accept(t *testing.T, snap *cluster.Snapshot, rep *Report, id, scope string) Acceptance {
	t.Helper()
	a, err := NewAcceptance(snap, rep.Survival, rep.Risks, id, scope, "homelab, on purpose", acceptDay)
	if err != nil {
		t.Fatalf("accept %s %s: %v", id, scope, err)
	}
	return a
}

func riskIDs(rep *Report, prefix string) []string {
	var out []string
	for _, r := range rep.Risks {
		if strings.HasPrefix(r.ID, prefix) {
			out = append(out, r.ID)
		}
	}
	return out
}

func shown(snap *cluster.Snapshot, rep *Report, accepted ...Acceptance) ([]Action, Judged) {
	j := JudgeAccepted(snap, rep.Risks, accepted)
	return WithAcceptances(rep.Actions, j, Offers(snap, rep.Survival, rep.Risks)), j
}

func ids(actions []Action) []string {
	var out []string
	for _, a := range actions {
		out = append(out, a.ID)
	}
	return out
}

// Every risk of the design has the next action of its id, and the offer to accept it; no other action has one.
func TestEveryRiskIsAnActionWithAnOffer(t *testing.T) {
	t.Parallel()
	snap, rep := analysed(t, designRunner(t, nil, nil, nil))
	if len(riskIDs(rep, "HOST_SINGLE_POINT:")) < 2 || len(riskIDs(rep, "POOL_MIN_SIZE_ONE")) != 1 {
		t.Fatalf("risks %+v", rep.Risks)
	}
	actions, _ := shown(snap, rep)
	for _, r := range rep.Risks {
		i := slices.IndexFunc(actions, func(a Action) bool { return a.ID == r.ID })
		if i < 0 || actions[i].Accept == nil || len(actions[i].Accept.Scopes) == 0 {
			t.Errorf("risk %s: no action with an offer in %v", r.ID, ids(actions))
		}
	}
	for _, a := range actions {
		if a.Accept != nil && !IsDesignRisk(a.ID) {
			t.Errorf("an offer on %s", a.ID)
		}
	}
	// A failure domain of OSDs is offered for the risk, the rule and all rules, each with the numbers of today.
	ssd := actions[slices.IndexFunc(actions, func(a Action) bool { return a.ID == "HOST_SINGLE_POINT:ssd_osd:hostA" })].Accept
	if got := []string{ssd.Scopes[0].Scope, ssd.Scopes[1].Scope, ssd.Scopes[2].Scope}; !slices.Equal(got, []string{ScopeRisk, ScopeRule, ScopeAll}) {
		t.Fatalf("scopes %v", got)
	}
	for _, want := range []string{"If the disks of host hostA are lost, pool vm-ssd (32 of 32 placement groups) loses data.", "also pools that are made later", "a host other than hostA and hostB"} {
		if !strings.Contains(ssd.Scopes[0].Sentence+ssd.Scopes[1].Sentence+ssd.Scopes[2].Sentence, want) {
			t.Errorf("no %q in %+v", want, ssd.Scopes)
		}
	}
}

// A rule accepted: its risk leaves the actions and the facts of its host; the other rule stays.
func TestAcceptARule(t *testing.T) {
	t.Parallel()
	r := designRunner(t, nil, nil, nil)
	snap, rep := analysed(t, r)
	a := accept(t, snap, rep, "HOST_SINGLE_POINT:ssd_osd:hostA", ScopeRule)
	if a.Rule != "ssd_osd" || a.Domain != "osd" || !slices.Equal(a.Hosts, []string{"hostA", "hostB"}) || len(a.Pools) != 1 || a.Pools[0] != (AcceptedPool{"vm-ssd", "data_lost"}) {
		t.Fatalf("acceptance %+v", a)
	}
	actions, j := shown(snap, rep, a)
	if slices.Contains(ids(actions), "HOST_SINGLE_POINT:ssd_osd:hostA") {
		t.Errorf("accepted risk shown: %v", ids(actions))
	}
	if len(riskIDs(rep, "HOST_SINGLE_POINT:hdd_osd:")) == 0 || !slices.Contains(ids(actions), riskIDs(rep, "HOST_SINGLE_POINT:hdd_osd:")[0]) {
		t.Errorf("the other rule is hidden: %v", ids(actions))
	}
	views := AcceptedViews([]Acceptance{a}, j, map[string]string{"HOST_SINGLE_POINT:ssd_osd:hostA": "Pool vm-ssd loses data"})
	if len(views) != 1 || !slices.Equal(views[0].Hides, []string{"Pool vm-ssd loses data"}) || views[0].Note != "homelab, on purpose" || !views[0].At.Equal(acceptDay) {
		t.Errorf("views %+v", views)
	}
	base := ProblemsOf(context.Background(), snap, DesignOf(context.Background(), snap))
	p := AcceptedProblems(base, rep.Risks, j)
	// hostA also holds both copies of some hdd placement groups when the hdd rule's worst host is hostA.
	hdd := Risk{}
	for _, r := range rep.Risks {
		if r.Rule == "hdd_osd" {
			hdd = r
		}
	}
	got := p.Hosts["hostA"]["singlePoint"].Map
	switch {
	case hdd.Host == "hostA" && (got["state"] != "fault" || got["pools"] != "vm-hdd"):
		t.Errorf("hostA %v", got)
	case hdd.Host != "hostA" && (got["state"] != "accepted" || got["accepted"] != "2026-12-29T10:00:00Z"):
		t.Errorf("hostA %v", got)
	}
	if base.Hosts["hostA"]["singlePoint"].Map["state"] != "fault" {
		t.Errorf("the facts of the analysis changed: %v", base.Hosts["hostA"]["singlePoint"].Map)
	}
}

// All rules accepted: no host-loss action, every host's fact accepted, and with no other warning the count of risks is 0.
func TestAcceptAllRules(t *testing.T) {
	t.Parallel()
	r := designRunner(t, nil, []map[string]any{
		{"pool": 1, "pool_name": "vm-hdd", "type": 1, "size": 2, "min_size": 2, "crush_rule": 0, "pg_num": 64},
		{"pool": 2, "pool_name": "vm-ssd", "type": 1, "size": 2, "min_size": 2, "crush_rule": 1, "pg_num": 32},
	}, nil)
	snap, rep := analysed(t, r)
	a := accept(t, snap, rep, "HOST_SINGLE_POINT:ssd_osd:hostA", ScopeAll)
	if a.Key() != "all:osd" || len(a.Pools) != 2 {
		t.Fatalf("acceptance %+v", a)
	}
	actions, j := shown(snap, rep, a)
	warnings := 0
	for _, x := range actions {
		if x.Severity != "info" {
			warnings++
		}
		if strings.HasPrefix(x.ID, "HOST_") {
			t.Errorf("shown %s", x.ID)
		}
	}
	if warnings != 0 {
		t.Errorf("risks found: %v", ids(actions))
	}
	p := AcceptedProblems(ProblemsOf(context.Background(), snap, DesignOf(context.Background(), snap)), rep.Risks, j)
	for name, f := range p.Hosts {
		if s := f["singlePoint"].Map["state"]; s == "fault" {
			t.Errorf("host %s: %v", name, f["singlePoint"].Map)
		}
	}
}

// One risk of each other kind can be accepted alone, and only for this risk.
func TestAcceptOneRisk(t *testing.T) {
	t.Parallel()
	r := designRunner(t, nil, append(designPools(), map[string]any{"pool": 3, "pool_name": "scratch", "type": 1, "size": 1, "min_size": 1, "crush_rule": 0, "pg_num": 8}), nil)
	var d map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &d); err != nil {
		t.Fatal(err)
	}
	d["pg_upmap_items"] = []any{map[string]any{"pgid": "1.0", "mappings": []any{map[string]any{"from": 0, "to": 20}}}}
	r.Set("osd_dump.json", mustJSON(d))
	snap, rep := analysed(t, r)
	for _, id := range []string{"POOL_SIZE_ONE", "POOL_MIN_SIZE_ONE", "UPMAP_LEFTOVER"} {
		if len(riskIDs(rep, id)) != 1 {
			t.Fatalf("no risk %s: %+v", id, rep.Risks)
		}
		if _, err := NewAcceptance(snap, rep.Survival, rep.Risks, id, ScopeRule, "", acceptDay); err == nil {
			t.Errorf("%s accepted for a rule", id)
		}
		a := accept(t, snap, rep, id, ScopeRisk)
		actions, j := shown(snap, rep, a)
		if slices.Contains(ids(actions), id) || len(j.Covered) != 1 {
			t.Errorf("%s: shown %v, covered %v", id, ids(actions), slices.Collect(maps.Keys(j.Covered)))
		}
		p := AcceptedProblems(ProblemsOf(context.Background(), snap, DesignOf(context.Background(), snap)), rep.Risks, j)
		switch id {
		case "POOL_SIZE_ONE":
			if s := p.Pools[3]["poolRedundancy"].Map; s["state"] != "accepted" || s["pool"] != "scratch" {
				t.Errorf("scratch %v", s)
			}
			if s := p.Pools[1]["poolRedundancy"].Map["state"]; s != "min-size-one" {
				t.Errorf("vm-hdd %v", s)
			}
		case "POOL_MIN_SIZE_ONE":
			if s := p.Pools[1]["poolRedundancy"].Map["state"]; s != "accepted" {
				t.Errorf("vm-hdd %v", s)
			}
		case "UPMAP_LEFTOVER":
			if s := p.Cluster["upmapLeftover"].Map["state"]; s != "accepted" {
				t.Errorf("upmap %v", s)
			}
		}
	}
	// Ceph's own warning of a pool with one copy is Ceph's: there is no risk of the plugin to accept then.
	raiseIn(t, r, nil, "POOL_NO_REDUNDANCY")
	_, rep = analysed(t, r)
	if len(riskIDs(rep, "POOL_SIZE_ONE")) != 0 {
		t.Errorf("risk beside Ceph's own check: %+v", rep.Risks)
	}
}

// A cluster of one host says it once, and accepting it clears cluster.one-host.
func TestAcceptOneHost(t *testing.T) {
	t.Parallel()
	var devs []dev
	for i := range 4 {
		devs = append(devs, dev{i, "solo", "hdd"})
	}
	snap, rep := analysed(t, designRunner(t, devs, []map[string]any{designPools()[0]}, designRules()[:1]))
	if got := riskIDs(rep, ""); !slices.Equal(got, []string{"POOL_MIN_SIZE_ONE", "ONE_HOST"}) {
		t.Fatalf("risks %v", got)
	}
	actions, j := shown(snap, rep, accept(t, snap, rep, "ONE_HOST", ScopeRisk))
	if slices.ContainsFunc(actions, func(a Action) bool { return strings.HasPrefix(a.ID, "HOST_") || a.ID == "ONE_HOST" }) {
		t.Errorf("shown %v", ids(actions))
	}
	p := AcceptedProblems(ProblemsOf(context.Background(), snap, DesignOf(context.Background(), snap)), rep.Risks, j)
	if s := p.Cluster["oneHost"].Map["state"]; s != "accepted" {
		t.Errorf("oneHost %v", s)
	}
}

// It comes back when it becomes worse than what was accepted, and says why; growth alone brings nothing back.
func TestComesBack(t *testing.T) {
	t.Parallel()
	snap, rep := analysed(t, designRunner(t, nil, nil, nil))
	single := accept(t, snap, rep, "HOST_SINGLE_POINT:ssd_osd:hostA", ScopeRisk)
	rule := accept(t, snap, rep, "HOST_SINGLE_POINT:ssd_osd:hostA", ScopeRule)
	all := accept(t, snap, rep, "HOST_SINGLE_POINT:ssd_osd:hostA", ScopeAll)
	const id = "HOST_SINGLE_POINT:ssd_osd:hostA"

	morePools := append(designPools(), map[string]any{"pool": 3, "pool_name": "vm-ssd2", "type": 1, "size": 2, "min_size": 2, "crush_rule": 1, "pg_num": 8})
	cases := []struct {
		name     string
		r        *cephcmdtest.Runner
		change   func(*cephcmdtest.Runner)
		accepted Acceptance
		back     string // "" stays accepted
		newPools []string
	}{
		{name: "another pool with data, one risk", r: designRunner(t, nil, morePools, nil), accepted: single, back: "pool vm-ssd2 is new since you accepted"},
		{name: "another pool without data, one risk", r: designRunner(t, nil, morePools, nil), accepted: single, change: emptyPool("vm-ssd2")},
		{name: "another pool, rule", r: designRunner(t, nil, morePools, nil), accepted: rule, newPools: []string{"vm-ssd2"}},
		{name: "another pool, all rules", r: designRunner(t, nil, morePools, nil), accepted: all, newPools: []string{"vm-ssd2"}},
		{name: "another host, rule", r: designRunner(t, append(designCase(), dev{10, "hostC", "hdd"}), nil, nil), accepted: rule, back: "host hostC is new since you accepted"},
		{name: "another host, all rules", r: designRunner(t, append(designCase(), dev{10, "hostC", "hdd"}), nil, nil), accepted: all, back: "host hostC is new since you accepted"},
		{name: "the rule changed", r: designRunner(t, nil, nil, changedSSDRule()), accepted: rule, back: "rule ssd_osd changed"},
		{name: "the rule changed, one risk", r: designRunner(t, nil, nil, changedSSDRule()), accepted: single, back: "rule ssd_osd changed"},
		{name: "a loss that takes more", r: designRunner(t, nil, nil, nil), accepted: withLoss(rule, "vm-ssd", string(IOStops)),
			back: "pool vm-ssd now loses data when the disks of host hostA are lost (when you accepted: stops I/O)"},
		{name: "a weaker failure domain", r: designRunner(t, nil, nil, nil), accepted: withDomain(all, "host"), back: "rule ssd_osd spreads copies over OSDs now, not over host buckets"},
		{name: "more placement groups and data", r: designRunner(t, nil, []map[string]any{designPools()[0],
			{"pool": 2, "pool_name": "vm-ssd", "type": 1, "size": 2, "min_size": 1, "crush_rule": 1, "pg_num": 64}}, nil), accepted: single, change: moreData},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.change != nil {
				c.change(c.r)
			}
			snap, rep := analysed(t, c.r)
			actions, j := shown(snap, rep, c.accepted)
			got := ""
			for _, a := range actions {
				if a.Back != nil && strings.HasPrefix(a.ID, "HOST_SINGLE_POINT:ssd_osd:") {
					got = a.Back.Reason
					if !a.Back.At.Equal(acceptDay) || a.Accept == nil {
						t.Errorf("back %+v, offer %v", a.Back, a.Accept)
					}
				}
			}
			if got != c.back {
				t.Errorf("back %q, want %q; shown %v", got, c.back, ids(actions))
			}
			if c.back == "" && slices.Contains(ids(actions), id) {
				t.Errorf("shown %v", ids(actions))
			}
			if !slices.Equal(j.New[c.accepted.Key()], c.newPools) {
				t.Errorf("new pools %v, want %v", j.New[c.accepted.Key()], c.newPools)
			}
			// Confirmed, the new pools are part of it, as they are now.
			if len(c.newPools) > 0 {
				if j := JudgeAccepted(snap, rep.Risks, []Acceptance{WithNewPools(snap, rep.Survival, c.accepted)}); len(j.New) != 0 || len(j.Covered) == 0 {
					t.Errorf("after confirming: new %v, covered %v", j.New, j.Covered)
				}
			}
		})
	}
}

func withLoss(a Acceptance, pool, loss string) Acceptance {
	a.Pools = slices.Clone(a.Pools)
	for i := range a.Pools {
		if a.Pools[i].Name == pool {
			a.Pools[i].Loss = loss
		}
	}
	return a
}

func withDomain(a Acceptance, domain string) Acceptance { a.Domain = domain; return a }

func changedSSDRule() []map[string]any {
	rules := designRules()
	rules[1]["steps"] = []map[string]any{{"op": "take", "item_name": "default~ssd"}, {"op": "chooseleaf_firstn", "num": 0, "type": "osd"}, {"op": "emit"}}
	return rules
}

func emptyPool(name string) func(*cephcmdtest.Runner) {
	return func(r *cephcmdtest.Runner) {
		var df map[string]any
		_ = json.Unmarshal(r.File("df_detail.json"), &df)
		for _, p := range df["pools"].([]any) {
			if p.(map[string]any)["name"] == name {
				p.(map[string]any)["stats"] = map[string]any{"stored": 0, "bytes_used": 0, "max_avail": 1 << 40, "objects": 0, "percent_used": 0}
			}
		}
		r.Set("df_detail.json", mustJSON(df))
	}
}

func moreData(r *cephcmdtest.Runner) {
	var df map[string]any
	_ = json.Unmarshal(r.File("df_detail.json"), &df)
	for _, p := range df["pools"].([]any) {
		p.(map[string]any)["stats"].(map[string]any)["stored"] = 900 << 30
	}
	r.Set("df_detail.json", mustJSON(df))
}

// With every risk accepted in every scope, a fault of now is told as before: every action that is not a risk of the
// design is the same, and every fact that is not one of the design is the same.
func TestFaultsStayWithEverythingAccepted(t *testing.T) {
	t.Parallel()
	r := designRunner(t, nil, nil, nil)
	var dump map[string]any
	_ = json.Unmarshal(r.File("osd_dump.json"), &dump)
	for _, o := range dump["osds"].([]any) {
		if id := o.(map[string]any)["osd"].(float64); id == 0 || id >= 6 {
			o.(map[string]any)["up"] = 0 // osd.0 down, every OSD of hostB down
		}
	}
	dump["pools"].([]any)[0].(map[string]any)["flags_names"] = "hashpspool,full"
	r.Set("osd_dump.json", mustJSON(dump))
	raiseIn(t, r, []string{"pauserd", "pausewr", "noout"}, "OSD_DOWN", "OSD_HOST_DOWN", "PG_AVAILABILITY", "PG_DEGRADED", "OBJECT_UNFOUND", "OSD_FULL", "POOL_FULL", "OSD_SCRUB_ERRORS")
	var brief map[string]any
	_ = json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief)
	for i, pg := range brief["pg_stats"].([]any) {
		switch i % 3 {
		case 0:
			pg.(map[string]any)["state"] = "undersized+degraded+peered"
		case 1:
			pg.(map[string]any)["state"] = "active+undersized+degraded"
		}
	}
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	snap, rep := analysed(t, r)

	var everything []Acceptance
	for _, risk := range rep.Risks {
		for _, scope := range []string{ScopeRisk, ScopeRule, ScopeAll} {
			if a, err := NewAcceptance(snap, rep.Survival, rep.Risks, risk.ID, scope, "", acceptDay); err == nil {
				everything = append(everything, a)
			}
		}
	}
	if len(everything) == 0 {
		t.Fatal("nothing to accept")
	}
	actions, j := shown(snap, rep, everything...)
	var before, after []Action
	for _, a := range rep.Actions {
		if !IsDesignRisk(a.ID) {
			before = append(before, a)
		}
	}
	for _, a := range actions {
		if !IsDesignRisk(a.ID) {
			after = append(after, a)
		}
	}
	if !reflect.DeepEqual(before, after) || len(before) < 8 {
		t.Errorf("faults changed or missing:\n%v\n%v", ids(before), ids(after))
	}
	for _, code := range []string{"OSD_DOWN", "OSD_HOST_DOWN", "PG_AVAILABILITY", "PG_DEGRADED", "OBJECT_UNFOUND", "OSD_FULL", "POOL_FULL", "CLIENT_IO_PAUSED"} {
		if !slices.Contains(ids(after), code) {
			t.Errorf("%s not told: %v", code, ids(after))
		}
	}
	base := ProblemsOf(context.Background(), snap, DesignOf(context.Background(), snap))
	j.Covered["ONE_HOST"], j.Covered["UPMAP_LEFTOVER"], j.Covered["POOL_SIZE_ONE"] = everything[0], everything[0], everything[0]
	p := AcceptedProblems(base, rep.Risks, j)
	design := func(kind, name string) bool { return slices.Contains(designFacts[kind], name) }
	compare := func(kind, id string, x, y Facts) {
		for name := range x {
			if !design(kind, name) && !reflect.DeepEqual(x[name], y[name]) {
				t.Errorf("%s %s: %s %v became %v", kind, id, name, x[name], y[name])
			}
		}
	}
	compare("cluster", "", base.Cluster, p.Cluster)
	for h := range base.Hosts {
		compare("host", h, base.Hosts[h], p.Hosts[h])
	}
	for id := range base.Pools {
		compare("pool", "", base.Pools[id], p.Pools[id])
	}
	if !reflect.DeepEqual(base.OSDs, p.OSDs) {
		t.Error("OSD facts changed")
	}
	if p.Hosts["hostB"]["hostDown"].Map["state"] != "fault" || p.Cluster["ioPaused"].Map["state"] != "fault" || p.Cluster["objectsUnfound"].Map["state"] != "fault" ||
		p.Pools[1]["poolFull"].Map["state"] != "full" || p.OSDs[0]["osdDown"].Map["state"] != "fault" || p.Cluster["pgsInactive"].Map["state"] != "fault" {
		t.Errorf("faults: hostB %v, io %v, unfound %v, pool %v, osd.0 %v, inactive %v", p.Hosts["hostB"]["hostDown"].Map, p.Cluster["ioPaused"].Map,
			p.Cluster["objectsUnfound"].Map, p.Pools[1]["poolFull"].Map, p.OSDs[0]["osdDown"].Map, p.Cluster["pgsInactive"].Map)
	}
}

// The code that tells the faults never reads an acceptance: outside accept.go, no file of the package names one.
func TestFaultsNeverReadAcceptances(t *testing.T) {
	t.Parallel()
	words := []string{"Acceptance", "Judged", "JudgeAccepted", "AcceptedProblems", "WithAcceptances", "Offers", "AcceptedViews", "Returned", "Offer"}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "accept.go" {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if ok && slices.Contains(words, id.Name) {
				// The two fields of Action that carry an offer and a return are set by WithAcceptances alone.
				if field := fset.Position(id.Pos()); name != "actions.go" || (id.Name != "Offer" && id.Name != "Returned") {
					t.Errorf("%s reads acceptances: %s", field, id.Name)
				}
			}
			return true
		})
	}
}

// What a file holds is checked: a wrong entry accepts nothing.
func TestValidate(t *testing.T) {
	t.Parallel()
	good := Acceptance{Scope: ScopeRule, Kind: RiskHostLoss, Rule: "r", Domain: "osd", At: acceptDay}
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Acceptance{
		{Scope: "everything", Kind: RiskHostLoss, At: acceptDay},
		{Scope: ScopeRisk, Kind: RiskHostLoss, Risk: "OSD_DOWN", At: acceptDay},
		{Scope: ScopeRisk, Kind: "fault", Risk: "OSD_DOWN", At: acceptDay},
		{Scope: ScopeAll, Kind: RiskOneCopy, Domain: "osd", At: acceptDay},
		{Scope: ScopeRule, Kind: RiskHostLoss, Domain: "osd", At: acceptDay},
		{Scope: ScopeRisk, Kind: RiskOneCopy, Risk: "POOL_SIZE_ONE"},
	} {
		if bad.Validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// A rule over hosts that depends on one host does so because OSDs are down or hosts are too few: a fault of now, which
// neither a person nor an entry that was written into the file by hand can accept, for any scope.
func TestARuleOverHostsIsNeverAccepted(t *testing.T) {
	t.Parallel()
	snap, rep := analysed(t, designRunner(t, nil, nil, nil))
	const id = "HOST_SINGLE_POINT:ssd_osd:hostA"
	i := slices.IndexFunc(rep.Risks, func(r Risk) bool { return r.ID == id })
	risks := slices.Clone(rep.Risks)
	risks[i].Domain = "host"
	if _, err := NewAcceptance(snap, rep.Survival, risks, id, ScopeRisk, "", acceptDay); err == nil {
		t.Error("the risk was accepted")
	}
	one := accept(t, snap, rep, id, ScopeRisk)
	one.Domain = "host"
	rule := accept(t, snap, rep, id, ScopeRule)
	rule.Domain = "host"
	all := accept(t, snap, rep, id, ScopeAll)
	all.Domain = "host"
	for _, a := range []Acceptance{one, rule, all} {
		if _, hidden := JudgeAccepted(snap, risks, []Acceptance{a}).Covered[id]; hidden {
			t.Errorf("an entry of scope %s hides it", a.Scope)
		}
	}
}
