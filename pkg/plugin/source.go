package plugin

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// entryCache remembers the entries of the newest snapshot for each kind, so that a page, a get and a source of one
// snapshot build them once.
type entryCache struct {
	mu   sync.Mutex
	seqs map[string]uint64
	keys map[string]string
	byID map[string][]entry
}

func (c *entryCache) get(k *kind, snap *cluster.Snapshot, s *session) ([]entry, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seqs == nil {
		c.seqs, c.keys, c.byID = map[string]uint64{}, map[string]string{}, map[string][]entry{}
	}
	// The cluster record also says how the commands reach the cluster, which changes without a new snapshot.
	var tr *transportBody
	key := ""
	if k.typ == typeCluster {
		tr = s.transportBody()
		key = tr.key()
	}
	// The facts also change with the accepted risks, which change without a new snapshot.
	if _, ok := factFields[k.typ]; ok {
		key += "\x00" + strconv.FormatUint(s.acceptedOf(snap.FSID).gen, 10)
	}
	if seq, ok := c.seqs[k.typ]; ok && seq == snap.Seq && c.keys[k.typ] == key {
		return c.byID[k.typ], nil
	}
	var entries []entry
	var err error
	if k.typ == typeCluster {
		entries, err = buildCluster(snap, tr)
		for i := range entries {
			entries[i].Name = s.spec.Name
		}
	} else {
		entries, err = k.build(snap)
	}
	if err != nil {
		return nil, err
	}
	entries = withFacts(k.typ, entries, s.problemsOf(snap))
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.ID, b.ID) })
	c.seqs[k.typ], c.keys[k.typ], c.byID[k.typ] = snap.Seq, key, entries
	return entries, nil
}

// readable says why the kind has no list in the snapshot, or nil when it has one.
func (k *kind) readable(snap *cluster.Snapshot) error {
	if st := snap.Part(k.part); !st.HasData() {
		return &partError{kind: k, part: k.part, status: st}
	}
	return nil
}

// entries are the records of the kind in the newest snapshot of the connection.
func (k *kind) entries(s *session, snap *cluster.Snapshot) ([]entry, error) {
	if err := k.readable(snap); err != nil {
		return nil, err
	}
	return s.entries.get(k, snap, s)
}

func reference(target resource.ReadTarget, id string) resource.ResourceReference {
	return resource.ResourceReference{Address: resource.ResourceAddress{
		Provider: target.Provider, Authority: target.Authority, Type: target.Type, Scope: []resource.ScopeEntry{}, ID: id,
	}}
}

func (k *kind) record(ref resource.ResourceReference, e entry) (resource.Record, error) {
	body, err := resource.JSONToValue(e.Raw)
	if err != nil {
		return resource.Record{}, &resource.ResourceOperationError{Err: err, Code: "PROVIDER_ERROR", Title: "Unreadable record", Message: "The record of " + k.noun + " " + e.ID + " is not a JSON object."}
	}
	if e.Incarnation != "" {
		ref.Incarnation = &e.Incarnation
	}
	rec := resource.Record{Reference: ref, Body: body, Representation: nativeRepresentation(), Coverage: resource.Coverage{Kind: "complete"}}
	if e.Facts != nil {
		rec.Derived = &resource.DerivedFacts{Facts: e.Facts}
	}
	return rec, nil
}

// newest returns the newest snapshot. A session whose hosts reach another cluster is over: it serves nothing.
func (s *session) newest() (*cluster.Snapshot, error) {
	snap, _ := s.current()
	if snap != nil && snap.Conn.State == cluster.ConnMismatch {
		return nil, &wrongClusterError{expected: snap.FSID, actual: snap.Conn.ActualFSID, pinned: s.spec.FSID != ""}
	}
	if snap == nil {
		return nil, errSessionClosed
	}
	return snap, nil
}

func (k *kind) get(_ context.Context, s *session, req resource.GetRequest) (resource.Record, error) {
	snap, err := s.newest()
	if err != nil {
		return resource.Record{}, err
	}
	if err := k.readable(snap); err != nil {
		return resource.Record{}, err
	}
	id := req.Reference.Address.ID
	e, found, err := k.lookup(s, snap, id)
	if err != nil {
		return resource.Record{}, err
	}
	if !found {
		return resource.Record{}, notFound(k, id)
	}
	return k.record(req.Reference, e)
}

// lookup finds one record: in the list, or where the kind says it may also be.
func (k *kind) lookup(s *session, snap *cluster.Snapshot, id string) (entry, bool, error) {
	entries, err := s.entries.get(k, snap, s)
	if err != nil {
		return entry{}, false, err
	}
	if i, ok := slices.BinarySearchFunc(entries, id, func(e entry, id string) int { return strings.Compare(e.ID, id) }); ok {
		return entries[i], true, nil
	}
	if k.find != nil {
		return k.find(snap, id)
	}
	return entry{}, false, nil
}

// scopeIDs is the set of ids a read's query scope selects, nil for any.
func scopeIDs(scope resource.QueryScope) *[]string {
	for _, c := range scope {
		if c.Dimension == dimensionID && c.Match == resource.ScopeOneOf && c.Values != nil {
			return c.Values
		}
	}
	return nil
}

func inScope(ids *[]string, id string) bool { return ids == nil || slices.Contains(*ids, id) }

// enumerate pages the kind sorted by ID. The cursor is the last ID of the previous page, so a record added or removed
// between two pages shifts no other onto or off a page.
func (k *kind) enumerate(_ context.Context, s *session, req resource.EnumerateRequest) (resource.SourcePage, error) {
	snap, err := s.newest()
	if err != nil {
		return resource.SourcePage{}, err
	}
	entries, err := k.entries(s, snap)
	if err != nil {
		return resource.SourcePage{}, err
	}
	ids := scopeIDs(req.Target.Scope)
	if ids != nil {
		entries = slices.DeleteFunc(slices.Clone(entries), func(e entry) bool { return !inScope(ids, e.ID) })
	}
	start := 0
	if req.Cursor != nil {
		after := *req.Cursor
		start, _ = slices.BinarySearchFunc(entries, after, func(e entry, id string) int { return strings.Compare(e.ID, id) })
		if start < len(entries) && entries[start].ID == after {
			start++
		}
	}
	size := int(req.PageSize)
	if size == 0 || size > resource.MaxPageRecords {
		size = resource.MaxPageRecords
	}
	end := min(start+size, len(entries))
	records := make([]resource.Record, 0, end-start)
	for _, e := range entries[start:end] {
		rec, err := k.record(reference(req.Target, e.ID), e)
		if err != nil {
			return resource.SourcePage{}, err
		}
		records = append(records, rec)
	}
	total := strconv.Itoa(len(entries))
	page := resource.SourcePage{
		Records: records, Count: resource.Count{Kind: "exact", Value: &total},
		Coverage: resource.Coverage{Kind: "complete"}, Consistency: "bestEffort",
	}
	if real, reason, cut := k.cutOf(snap); cut && ids == nil {
		total = strconv.Itoa(real)
		page.Coverage = resource.Coverage{Kind: "partial", Reason: reason}
	}
	if end < len(entries) && end > start {
		next := entries[end-1].ID
		page.NextCursor = &next
	}
	return page, nil
}

type seenRecord struct {
	raw, facts []byte
	name       string
	ref        resource.ResourceReference
}

// source gives the records of the kind from the newest snapshot, then each record that a later snapshot changed, added
// or removed. A snapshot in which nothing of the kind changed sends nothing.
func (k *kind) source(ctx context.Context, s *session, req resource.SourceRequest, emit resource.SourceEmitter) error {
	ids := scopeIDs(req.Target.Scope)
	var point string
	if req.Point != nil {
		point = req.Point.ID
		ids = &[]string{point}
	}
	seen := map[string]seenRecord{}
	first := true
	// The host ends a first load that the plugin has not begun within 30 s, and the SDK sends Begin only with the first
	// Snapshot. The first complete read of a cluster can take longer on a slow link, so where the wait can be long (no
	// snapshot yet, or the part of the kind is not read yet) an empty first batch begins the session: the host then allows
	// the progress limit of 5 minutes. It gives no row and no commit; the page keeps "loading" until the real snapshot, and a
	// failure after it still arrives as a failure. A point read has no long wait and is never begun early.
	begun := false
	begin := func() error {
		if begun || !first || req.Point != nil {
			return nil
		}
		begun = true
		return emit.Snapshot(ctx, nil)
	}
	if snap, _ := s.current(); snap == nil {
		if err := begin(); err != nil {
			return err
		}
	}
	var version uint64
	for {
		snap, v, err := s.next(ctx, version)
		if err != nil {
			return err
		}
		version = v
		if _, err := s.newest(); err != nil {
			return err // another cluster answers: the watch ends
		}
		current, err := k.visible(s, snap, ids, point)
		if err != nil {
			if first && !beingRead(err) {
				return err
			}
			// A part whose first read is on its way is waited for: a watch that ended now would be followed no more.
			// A kind that had a list keeps it: its parts keep their last data, with their age in the records.
			if err := begin(); err != nil {
				return err
			}
			continue
		}
		var observations []resource.SourceObservation
		var changes []resource.SourceChange
		next := make(map[string]seenRecord, len(current))
		for _, e := range current {
			prev, known := seen[e.ID]
			if known && bytes.Equal(prev.raw, e.Raw) && bytes.Equal(prev.facts, e.FactsRaw) && prev.name == e.Name {
				next[e.ID] = prev
				continue
			}
			rec, err := k.record(reference(req.Target, e.ID), e)
			if err != nil {
				return err
			}
			next[e.ID] = seenRecord{raw: e.Raw, facts: e.FactsRaw, name: e.Name, ref: rec.Reference}
			// The facts go with the record: the host's checks read those of the stream (CephChecksProof).
			observation := resource.SourceObservation{Record: resource.CompactSourceRecord(rec), Derived: rec.Derived}
			if e.Name != "" {
				name := e.Name
				observation.DisplayName = &name
			}
			observations = append(observations, observation)
			changes = append(changes, resource.SourceChange{Kind: resource.SourceChangeUpsert, Observation: &observation})
		}
		if first {
			if err := emit.Snapshot(ctx, observations); err != nil {
				return err
			}
			coverage := k.sourceCoverage(snap, ids)
			if err := emit.EndSnapshot(ctx, coverage, resource.ContinuityBestEffort); err != nil {
				return err
			}
			first = false
		} else {
			for id, prev := range seen {
				if _, ok := next[id]; !ok {
					ref := prev.ref
					changes = append(changes, resource.SourceChange{Kind: resource.SourceChangeRemove, Reference: &ref})
				}
			}
			if len(changes) > 0 {
				sort.SliceStable(changes, func(i, j int) bool { return changeID(changes[i]) < changeID(changes[j]) })
				var coverage *resource.SourceCoverage
				if _, _, cut := k.cutOf(snap); cut && ids == nil {
					c := k.sourceCoverage(snap, ids)
					coverage = &c
				}
				if err := emit.Changes(ctx, changes, coverage); err != nil {
					return err
				}
			}
		}
		seen = next
	}
}

// beingRead says whether err is only that the part of the kind has not been read yet.
func beingRead(err error) bool {
	var part *partError
	return errors.As(err, &part) && part.status.State == cluster.StatePending
}

// cutOf says whether the list of the kind in the snapshot is cut.
func (k *kind) cutOf(snap *cluster.Snapshot) (int, string, bool) {
	if k.cut == nil {
		return 0, "", false
	}
	return k.cut(snap)
}

// sourceCoverage is the coverage of a watch: exhausted, or partial when the list is cut.
func (k *kind) sourceCoverage(snap *cluster.Snapshot, ids *[]string) resource.SourceCoverage {
	coverage := resource.SourceCoverage{
		Enumeration: resource.EnumerationExhausted, Consistency: resource.ConsistencyBestEffort,
		Limitations: []string{"the cluster is read at an interval; states between two reads are not observed"},
	}
	if _, reason, cut := k.cutOf(snap); cut && ids == nil {
		coverage.Enumeration = resource.EnumerationPartial
		coverage.Limitations = append(coverage.Limitations, reason)
	}
	return coverage
}

func changeID(c resource.SourceChange) string {
	if c.Observation != nil {
		return c.Observation.Record.Reference.Address.ID
	}
	return c.Reference.Address.ID
}

// visible are the records of the kind that a source with this scope watches: the list, narrowed by id, and for a point
// read the one record, found where the kind may keep it outside its list.
func (k *kind) visible(s *session, snap *cluster.Snapshot, ids *[]string, point string) ([]entry, error) {
	if err := k.readable(snap); err != nil {
		return nil, err
	}
	if point != "" {
		e, found, err := k.lookup(s, snap, point)
		if err != nil || !found {
			return nil, err
		}
		return []entry{e}, nil
	}
	entries, err := s.entries.get(k, snap, s)
	if err != nil {
		return nil, err
	}
	if ids == nil {
		return entries, nil
	}
	return slices.DeleteFunc(slices.Clone(entries), func(e entry) bool { return !inScope(ids, e.ID) }), nil
}
