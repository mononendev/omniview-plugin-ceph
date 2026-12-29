package plugin

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// The facts are what the checks of checks/ceph.yaml read: pkg/analysis computes them from the snapshot, and each record
// of the cluster, a host, an OSD and a pool carries those of its object. A fact is absent while the data it needs is not
// fresh: the check is unknown then, and a finding stays open.

func stringMap(name, description string) resource.FactField {
	return resource.FactField{Name: name, Kind: resource.FactKindStringMap, Description: description}
}

// factFields declares the facts of each type, as the records carry them.
var factFields = map[string][]resource.FactField{
	typeCluster: {
		stringMap("pgsInactive", "Ceph's PG_AVAILABILITY: state, message, cause, since or seen."),
		stringMap("objectsUnfound", "Ceph's OBJECT_UNFOUND: state, message, since or seen."),
		stringMap("dataDamaged", "Ceph's OSD_SCRUB_ERRORS or PG_DAMAGED: state, message, since or seen."),
		stringMap("ioPaused", "The pause flags: state, flags, what, since or seen."),
		{Name: "flagsSet", Kind: resource.FactKindStrings, Description: "The cluster flags that are set and that are usually cleared after a maintenance."},
		stringMap("flagSince", "When each flag of flagsSet was set, by the cluster log."),
		stringMap("flagSeen", "When this connection first saw each flag of flagsSet that the log does not date."),
		stringMap("recoveryBlocked", "Placement groups whose recovery stops at an OSD that is too full: state, count, osds, since or seen."),
		stringMap("cannotPlace", "Placement groups that the CRUSH rule cannot place: state, count, pools, since or seen."),
		stringMap("redundancyReduced", "Ceph's PG_DEGRADED that no down OSD that is in, full OSD or rule explains: state (ok, explained, fault), by, message, since or seen, progress (when the count of degraded objects last fell), downOut (when Ceph marked out the last down OSD, taken as mon_osd_down_out_interval after it went down)."),
		{Name: "healthOther", Kind: resource.FactKindStrings, Description: "The raised health checks of Ceph that no other check judges, or whose check finds nothing that explains them; past 64, the last entry MORE says how many more."},
		stringMap("healthSeverity", "The severity of each code of healthOther: error or warning."),
		stringMap("healthText", "Ceph's message of each code of healthOther."),
		stringMap("healthSince", "When Ceph raised each code of healthOther, by the cluster log."),
		stringMap("healthSeen", "When this connection first saw each code of healthOther that the log does not date."),
		stringMap("oneHost", "Every OSD is on one host: state (ok, fault, accepted), host; accepted (when) and scope where a person accepted it."),
		stringMap("upmapLeftover", "Exceptions of the OSD map for OSDs that do not exist: state (ok, fault, accepted), count; accepted (when) and scope where a person accepted them."),
	},
	typeHost: {
		stringMap("hostDown", "Every OSD of the host is down: state, osds, noout, since or seen."),
		stringMap("singlePoint", "Pools that lose data if the disks of the host are lost: state (ok, fault, accepted, one-host), pools, count; accepted (when) and scope where a person accepted every one of them."),
	},
	typeOSD: {
		stringMap("osdDown", "The OSD is down: state, host, hostDown, noout, in, since or seen."),
		stringMap("osdUsage", "How full the OSD is: state (ok, nearfull, backfillfull, full), used, limit."),
	},
	typePool: {
		stringMap("poolRedundancy", "How many copies the pool keeps: state (ok, one-copy, min-size-one, accepted), pool, size, min_size; accepted (when) and scope where a person accepted it."),
		stringMap("poolFull", "Whether the pool takes writes: state (ok, nearfull, full), why."),
	},
}

// problemCache keeps the facts of the newest snapshot, and the part of them that needs the placement engine for as long
// as the OSD map and the placement groups are the same.
type problemCache struct {
	mu        sync.Mutex
	seq       uint64
	problems  *analysis.Problems
	designKey analysis.DesignKey
	design    *analysis.Design
	// accepted are problems with the accepted risks marked, for the snapshot seq and the file's generation gen.
	accepted      *analysis.Problems
	acceptedSeq   uint64
	acceptedGen   uint64
	acceptedValid bool
}

// designTimeout bounds the work of the placement engine for the facts of one snapshot.
const designTimeout = 30 * time.Second

// problemsOf are the facts of snap, with the risks of the design that people accepted marked accepted. Only those facts
// read the acceptances (analysis.AcceptedProblems); the facts of every fault are those of analysis.ProblemsOf.
func (s *session) problemsOf(snap *cluster.Snapshot) *analysis.Problems {
	base := s.faultProblems(snap)
	st := s.acceptedOf(snap.FSID)
	c := &s.problems
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.acceptedValid && c.acceptedSeq == snap.Seq && c.acceptedGen == st.gen {
		return c.accepted
	}
	accepted := base
	if len(st.list) > 0 {
		risks := c.design.Risks(snap)
		accepted = analysis.AcceptedProblems(base, risks, analysis.JudgeAccepted(snap, risks, st.list))
	}
	c.accepted, c.acceptedSeq, c.acceptedGen, c.acceptedValid = accepted, snap.Seq, st.gen, true
	return accepted
}

// faultProblems are the facts of snap as analysis.ProblemsOf computes them.
func (s *session) faultProblems(snap *cluster.Snapshot) *analysis.Problems {
	c := &s.problems
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.problems != nil && c.seq == snap.Seq {
		return c.problems
	}
	life := s.life
	if life == nil { // a session that a test builds
		life = context.Background()
	}
	if key := analysis.KeyOf(snap); c.design == nil || c.designKey != key {
		ctx, cancel := context.WithTimeout(life, designTimeout)
		c.design, c.designKey = analysis.DesignOf(ctx, snap), key
		if ctx.Err() != nil {
			c.design = nil // cut short: computed again with the next snapshot
		}
		cancel()
	}
	c.problems, c.seq = analysis.ProblemsOf(life, snap, c.design), snap.Seq
	return c.problems
}

// factsOf picks the facts of the records of one kind.
func factsOf(typ string, p *analysis.Problems, id string) analysis.Facts {
	switch typ {
	case typeCluster:
		return p.Cluster
	case typeHost:
		return p.Hosts[id]
	case typePool:
		if n, err := strconv.ParseInt(id, 10, 64); err == nil {
			return p.Pools[n]
		}
	}
	return nil
}

// withFacts gives the entries of a kind that checks judge the facts of their objects.
func withFacts(typ string, entries []entry, p *analysis.Problems) []entry {
	if _, ok := factFields[typ]; !ok || p == nil {
		return entries
	}
	var osdFacts map[string]analysis.Facts
	if typ == typeOSD {
		osdFacts = make(map[string]analysis.Facts, len(p.OSDs))
		for id, f := range p.OSDs {
			osdFacts["osd."+strconv.Itoa(int(id))] = f
		}
	}
	for i := range entries {
		var facts analysis.Facts
		if osdFacts != nil {
			facts = osdFacts[entries[i].ID]
		} else {
			facts = factsOf(typ, p, entries[i].ID)
		}
		if len(facts) == 0 {
			continue
		}
		values := make(map[string]resource.FactValue, len(facts))
		for name, f := range facts {
			if f.List != nil {
				values[name] = resource.StringsFact(f.List)
			} else {
				values[name] = resource.StringMapFact(f.Map)
			}
		}
		entries[i].Facts = values
		// A map encodes with its keys sorted: equal facts give equal bytes.
		entries[i].FactsRaw, _ = json.Marshal(values)
	}
	return entries
}
