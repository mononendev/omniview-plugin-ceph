package plugin

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/omniviewdev/plugin-sdk/pkg/link"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// The bodies of the records are the typed values of the snapshot, as they are, plus what a reader needs to tell absent,
// denied, stale and zero apart: a member is absent when it was not read, and Unread names each part of the record that
// is not fresh and why. Nothing is derived that the cluster did not say, except counts and the key and relationship
// members the host reads.

// zeroUUID is the uuid of the OSD map for an id that has none.
const zeroUUID = "00000000-0000-0000-0000-000000000000"

// entry is one record of a kind, as its body holds it.
type entry struct {
	ID  string
	Raw []byte
	// Incarnation names this object apart from a later one of the same id: the fsid of a cluster, the uuid of an OSD.
	// Empty: no claim.
	Incarnation string
	// Name is what a person calls the object where it is not its id: a pool's name, the connection's name of the
	// cluster. Empty where the id is the name.
	Name string
	// Facts are what the checks read of the object (facts.go), and FactsRaw their bytes, to tell a change.
	Facts    map[string]resource.FactValue
	FactsRaw []byte
}

// partNote says that a part that fills a record is not fresh.
type partNote struct {
	Part   cluster.Part  `json:"part"`
	State  cluster.State `json:"state"`
	DataAt *time.Time    `json:"data_at,omitempty"`
	Cause  string        `json:"cause,omitempty"`
}

// unreadOf lists, in the order given, the parts that are not ok. A part the snapshot has no word on is failed.
func unreadOf(s *cluster.Snapshot, parts ...cluster.Part) []partNote {
	var notes []partNote
	for _, p := range parts {
		st, known := s.Parts[p]
		if known && st.State == cluster.StateOK {
			continue
		}
		note := partNote{Part: p, State: st.State, Cause: st.Cause}
		if !known || note.State == "" {
			note.State = cluster.StateFailed
		}
		if st.HasData() {
			at := st.DataAt
			note.DataAt = &at
		}
		notes = append(notes, note)
	}
	return notes
}

// observedBody is embedded in every body but the cluster's.
type observedBody struct {
	Unread []partNote `json:"unread,omitempty"`
}

// refs hold the ids of the records a body refers to, as text, for the relationships the host reads.
type refs struct {
	Host         string   `json:"host,omitempty"`
	Rule         string   `json:"rule,omitempty"`
	Parent       string   `json:"parent,omitempty"`
	Pool         string   `json:"pool,omitempty"`
	Filesystem   string   `json:"filesystem,omitempty"`
	MetadataPool string   `json:"metadata_pool,omitempty"`
	DataPools    []string `json:"data_pools,omitempty"`
}

func marshalEntry(id string, body any) (entry, error) {
	raw, err := json.Marshal(body)
	return entry{ID: id, Raw: raw}, err
}

// keyValue is a value for a key field of the SDK's kind, or empty when the kind refuses it: a name that would not be a
// key of that kind has none.
func keyValue(kind, fsid, name string) string {
	k, ok := link.Core().Lookup(kind)
	if !ok {
		return ""
	}
	value, ok := k.Normalize(fsid + "/" + name)
	if !ok {
		return ""
	}
	return value
}

type clusterKeys struct {
	FSID string `json:"fsid"`
}

// partBody is the state of one part in the cluster record. It holds no time that changes with each read: DataAt is
// given for a part that is not ok, whose data stays as it is until the part is read again.
type partBody struct {
	Part     cluster.Part   `json:"part"`
	State    cluster.State  `json:"state"`
	DataAt   *time.Time     `json:"data_at,omitempty"`
	Cause    string         `json:"cause,omitempty"`
	Detail   string         `json:"detail,omitempty"`
	Commands []cephcmd.Name `json:"commands"`
}

// osdCounts counts the OSDs of the OSD map. An id that only the CRUSH map lists is none: it is not a daemon that is down.
type osdCounts struct {
	Total int `json:"total"`
	Up    int `json:"up"`
	In    int `json:"in"`
}

type monCounts struct {
	Total    int  `json:"total"`
	InQuorum *int `json:"in_quorum,omitempty"`
}

type problemPGCounts struct {
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
}

// counts are what the lists hold, for each list that was read. A count of a list that has no data is absent, never 0.
type counts struct {
	OSDs        *osdCounts       `json:"osds,omitempty"`
	Hosts       *int             `json:"hosts,omitempty"`
	Pools       *int             `json:"pools,omitempty"`
	ProblemPGs  *problemPGCounts `json:"problem_pgs,omitempty"`
	Mons        *monCounts       `json:"mons,omitempty"`
	Mgrs        *int             `json:"mgrs,omitempty"`
	Filesystems *int             `json:"filesystems,omitempty"`
}

type clusterBody struct {
	FSID string `json:"fsid"`
	// DataAsOf is the time of the snapshot to the minute, so that the record of a quiet cluster changes at most once
	// a minute. Actions give the exact times in their data member.
	DataAsOf       time.Time            `json:"data_as_of"`
	Release        cluster.ReleaseInfo  `json:"release"`
	Connection     cluster.Connection   `json:"connection"`
	Manager        cluster.Manager      `json:"manager"`
	Flags          []string             `json:"flags"`
	Ratios         *cluster.Ratios      `json:"ratios,omitempty"`
	Health         *cluster.Health      `json:"health,omitempty"`
	Capacity       *cluster.Capacity    `json:"capacity,omitempty"`
	IO             *cluster.IO          `json:"io,omitempty"`
	Recovery       *cluster.Recovery    `json:"recovery,omitempty"`
	PGStates       []cluster.StateCount `json:"pg_states"`
	Balancer       *cluster.Balancer    `json:"balancer,omitempty"`
	Counts         counts               `json:"counts"`
	Parts          []partBody           `json:"parts"`
	PlacementError string               `json:"placement_error,omitempty"`
	Sensitive      bool                 `json:"sensitive"`
	// Changes: the connection offers the guarded changes (`changes: true` in its entry of the plugin's cluster file).
	Changes bool        `json:"changes"`
	Keys    clusterKeys `json:"keys"`
	// Transport says which node or toolbox pod runs ceph and why it cannot.
	Transport *transportBody `json:"transport,omitempty"`
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func hasData(s *cluster.Snapshot, p cluster.Part) bool { return s.Parts[p].HasData() }

func buildCluster(s *cluster.Snapshot, tr *transportBody) ([]entry, error) {
	body := clusterBody{
		FSID: s.FSID, DataAsOf: s.Time.UTC().Truncate(time.Minute), Release: s.Release, Connection: s.Conn, Manager: s.Manager, Flags: nonNil(s.Flags), Ratios: s.Ratios, Health: s.Health,
		Capacity: s.Capacity, IO: s.IO, Recovery: s.Recovery, PGStates: nonNil(s.PGStates), Balancer: s.Balancer,
		PlacementError: s.PlacementError, Sensitive: s.Sensitive, Changes: s.Changes, Keys: clusterKeys{FSID: s.FSID}, Transport: tr,
	}
	if hasData(s, cluster.PartOSDMap) {
		c := osdCounts{}
		for _, o := range s.OSDs {
			if !o.Exists {
				continue
			}
			c.Total++
			if o.Up {
				c.Up++
			}
			if o.In {
				c.In++
			}
		}
		body.Counts.OSDs = &c
		body.Counts.Hosts = new(len(s.Hosts))
		body.Counts.Pools = new(len(s.Pools))
	}
	if hasData(s, cluster.PartPGs) {
		body.Counts.ProblemPGs = &problemPGCounts{Total: s.ProblemPGsTotal, Truncated: s.ProblemPGsTruncated}
	}
	if hasData(s, cluster.PartMons) {
		m := monCounts{Total: len(s.Mons)}
		known := true
		in := 0
		for _, mon := range s.Mons {
			switch {
			case mon.InQuorum == nil:
				known = false
			case *mon.InQuorum:
				in++
			}
		}
		if known {
			m.InQuorum = &in
		}
		body.Counts.Mons = &m
	}
	if hasData(s, cluster.PartMgrs) {
		body.Counts.Mgrs = new(len(s.Mgrs))
	}
	if hasData(s, cluster.PartFS) {
		body.Counts.Filesystems = new(len(s.Filesystems))
	}
	for _, p := range cluster.Parts() {
		st := s.Parts[p]
		pb := partBody{Part: p, State: st.State, Cause: st.Cause, Detail: st.Detail, Commands: nonNil(st.Commands)}
		if pb.State == "" {
			pb.State = cluster.StateFailed
		}
		if st.HasData() && st.State != cluster.StateOK {
			at := st.DataAt
			pb.DataAt = &at
		}
		body.Parts = append(body.Parts, pb)
	}
	// The snapshot is immutable: lists that Ceph left empty are written as empty lists on a copy.
	if body.Health != nil {
		health := *body.Health
		health.Checks = nonNil(health.Checks)
		body.Health = &health
	}
	if body.Capacity != nil {
		capacity := *body.Capacity
		capacity.ByClass = nonNil(capacity.ByClass)
		body.Capacity = &capacity
	}
	if body.Recovery != nil {
		recovery := *body.Recovery
		recovery.Events = nonNil(recovery.Events)
		body.Recovery = &recovery
	}
	e, err := marshalEntry(s.FSID, body)
	// A cluster is never made again with the same fsid: the host can hold a fix to it.
	e.Incarnation = s.FSID
	return []entry{e}, err
}

type hostKeys struct {
	Host string `json:"host,omitempty"`
}

type hostBody struct {
	cluster.Host
	OSDCount int `json:"osd_count"`
	OSDsUp   int `json:"osds_up"`
	OSDsIn   int `json:"osds_in"`
	// TotalKB and UsedKB are the sums over the host's OSDs, and only when every one of them reported its usage.
	TotalKB *uint64  `json:"total_kb,omitempty"`
	UsedKB  *uint64  `json:"used_kb,omitempty"`
	Keys    hostKeys `json:"keys"`
	observedBody
}

func buildHosts(s *cluster.Snapshot) ([]entry, error) {
	byID := make(map[int32]*cluster.OSD, len(s.OSDs))
	for i := range s.OSDs {
		byID[s.OSDs[i].ID] = &s.OSDs[i]
	}
	notes := unreadOf(s, cluster.PartOSDMap, cluster.PartUsage)
	out := make([]entry, 0, len(s.Hosts))
	for _, h := range s.Hosts {
		b := hostBody{Host: h, Keys: hostKeys{Host: keyValue(link.KindCephHost, s.FSID, h.Name)}, observedBody: observedBody{Unread: notes}}
		b.OSDs = nonNil(h.OSDs)
		b.Parents = nonNil(h.Parents)
		var total, used uint64
		complete := len(h.OSDs) > 0
		for _, id := range h.OSDs {
			o := byID[id]
			if o == nil {
				complete = false
				continue
			}
			if !o.Exists {
				continue
			}
			b.OSDCount++
			if o.Up {
				b.OSDsUp++
			}
			if o.In {
				b.OSDsIn++
			}
			if o.KB == nil || o.KBUsed == nil {
				complete = false
			} else {
				total += *o.KB
				used += *o.KBUsed
			}
		}
		if complete {
			b.TotalKB, b.UsedKB = &total, &used
		}
		e, err := marshalEntry(h.Name, b)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

type osdBody struct {
	cluster.OSD
	// Status is "up", "down", with "in" or "out", or "destroyed".
	Status string `json:"status"`
	Refs   refs   `json:"refs"`
	observedBody
}

func osdStatus(o cluster.OSD) string {
	if o.Destroyed {
		return "destroyed"
	}
	state := "down"
	if o.Up {
		state = "up"
	}
	if o.In {
		return state + "/in"
	}
	return state + "/out"
}

func buildOSDs(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartOSDMap, cluster.PartUsage, cluster.PartMetadata)
	out := make([]entry, 0, len(s.OSDs))
	for _, o := range s.OSDs {
		if o.Name == "" {
			o.Name = "osd." + strconv.Itoa(int(o.ID))
		}
		b := osdBody{OSD: o, Status: osdStatus(o), Refs: refs{Host: o.Host}, observedBody: observedBody{Unread: notes}}
		e, err := marshalEntry(o.Name, b)
		if err != nil {
			return nil, err
		}
		// An OSD made again under the same id gets another uuid: the host can hold a fix to this one. The zero uuid,
		// of an id that was never made, claims nothing.
		if o.UUID != "" && o.UUID != zeroUUID {
			e.Incarnation = o.UUID
		}
		out = append(out, e)
	}
	return out, nil
}

type poolKeys struct {
	Pool string `json:"pool,omitempty"`
}

type poolBody struct {
	cluster.Pool
	Keys poolKeys `json:"keys"`
	Refs refs     `json:"refs"`
	observedBody
}

func buildPools(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartOSDMap, cluster.PartPoolUsage, cluster.PartPoolIO, cluster.PartAutoscale)
	out := make([]entry, 0, len(s.Pools))
	for _, p := range s.Pools {
		p.Flags, p.Applications = nonNil(p.Flags), nonNil(p.Applications)
		b := poolBody{Pool: p, Keys: poolKeys{Pool: keyValue(link.KindCephPool, s.FSID, p.Name)}, Refs: refs{Rule: strconv.FormatInt(p.CrushRule, 10)}, observedBody: observedBody{Unread: notes}}
		e, err := marshalEntry(strconv.FormatInt(p.ID, 10), b)
		if err != nil {
			return nil, err
		}
		e.Name = p.Name
		out = append(out, e)
	}
	return out, nil
}

type bucketBody struct {
	cluster.CrushBucket
	Refs refs `json:"refs"`
	observedBody
}

func buildBuckets(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartOSDMap)
	out := make([]entry, 0, len(s.CrushBuckets))
	for _, bk := range s.CrushBuckets {
		bk.Children = nonNil(bk.Children)
		b := bucketBody{CrushBucket: bk, observedBody: observedBody{Unread: notes}}
		if bk.Parent != nil {
			b.Refs.Parent = strconv.FormatInt(int64(*bk.Parent), 10)
		}
		e, err := marshalEntry(strconv.FormatInt(int64(bk.ID), 10), b)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

type ruleBody struct {
	cluster.CrushRule
	observedBody
}

func buildRules(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartOSDMap)
	out := make([]entry, 0, len(s.CrushRules))
	for _, r := range s.CrushRules {
		r.Steps = nonNil(r.Steps)
		e, err := marshalEntry(strconv.FormatInt(r.ID, 10), ruleBody{CrushRule: r, observedBody: observedBody{Unread: notes}})
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

type pgBody struct {
	cluster.PG
	// Clean is true for a PG that is exactly active+clean, which only a lookup by id can return.
	Clean bool `json:"clean"`
	Refs  refs `json:"refs"`
	observedBody
}

// cutPGs says that the problem-PG list of the snapshot holds only the first of them.
func cutPGs(s *cluster.Snapshot) (int, string, bool) {
	if !s.ProblemPGsTruncated {
		return 0, "", false
	}
	return s.ProblemPGsTotal, fmt.Sprintf("the list holds the first %d of the %d placement groups that are not active+clean",
		len(s.ProblemPGs), s.ProblemPGsTotal), true
}

func pgEntry(pg cluster.PG, notes []partNote) (entry, error) {
	pg.Up, pg.Acting = nonNil(pg.Up), nonNil(pg.Acting)
	b := pgBody{PG: pg, Clean: pg.State == "active+clean", Refs: refs{Pool: strconv.FormatInt(pg.Pool, 10)}, observedBody: observedBody{Unread: notes}}
	return marshalEntry(pg.ID, b)
}

func buildPGs(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartPGs)
	out := make([]entry, 0, len(s.ProblemPGs))
	for _, pg := range s.ProblemPGs {
		e, err := pgEntry(pg, notes)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// findPG finds any PG of the last `pg dump pgs_brief`, not only the problem ones.
func findPG(s *cluster.Snapshot, id string) (entry, bool, error) {
	want, ok := cephcmd.ParsePGID(id)
	if !ok || want.String() != id {
		return entry{}, false, nil
	}
	briefs, _ := s.PGBriefs()
	i, found := slices.BinarySearchFunc(briefs, want, func(b cephcmd.PGBrief, want cephcmd.PGID) int { return b.PGID.Compare(want) })
	if !found {
		return entry{}, false, nil
	}
	b := briefs[i]
	e, err := pgEntry(cluster.PG{ID: id, Pool: b.PGID.Pool, State: b.State, Up: b.Up, Acting: b.Acting, UpPrimary: b.UpPrimary, ActingPrimary: b.ActingPrimary}, unreadOf(s, cluster.PartPGs))
	return e, true, err
}

type monBody struct {
	cluster.Mon
	observedBody
}

func buildMons(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartMons, cluster.PartStatus)
	out := make([]entry, 0, len(s.Mons))
	for _, m := range s.Mons {
		m.Addrs = nonNil(m.Addrs)
		e, err := marshalEntry(m.Name, monBody{Mon: m, observedBody: observedBody{Unread: notes}})
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

type mgrBody struct {
	cluster.Mgr
	observedBody
}

func buildMgrs(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartMgrs)
	out := make([]entry, 0, len(s.Mgrs))
	for _, m := range s.Mgrs {
		e, err := marshalEntry(m.Name, mgrBody{Mgr: m, observedBody: observedBody{Unread: notes}})
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

type mdsBody struct {
	cluster.MDS
	Refs refs `json:"refs"`
	observedBody
}

func buildMDSs(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartFS)
	out := make([]entry, 0, len(s.MDSs))
	for _, m := range s.MDSs {
		e, err := marshalEntry(m.Name, mdsBody{MDS: m, Refs: refs{Filesystem: m.Filesystem}, observedBody: observedBody{Unread: notes}})
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

type fsBody struct {
	cluster.Filesystem
	Refs refs `json:"refs"`
	observedBody
}

func buildFilesystems(s *cluster.Snapshot) ([]entry, error) {
	notes := unreadOf(s, cluster.PartFS)
	out := make([]entry, 0, len(s.Filesystems))
	for _, f := range s.Filesystems {
		f.DataPools, f.Failed, f.Damaged = nonNil(f.DataPools), nonNil(f.Failed), nonNil(f.Damaged)
		r := refs{MetadataPool: strconv.FormatInt(f.MetadataPool, 10)}
		for _, p := range f.DataPools {
			r.DataPools = append(r.DataPools, strconv.FormatInt(p, 10))
		}
		e, err := marshalEntry(f.Name, fsBody{Filesystem: f, Refs: r, observedBody: observedBody{Unread: notes}})
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// transportFailure is the words of a node or a pod that cannot be used, as the shared SSH package or the toolbox
// runner writes them.
type transportFailure struct {
	Class      string `json:"class"`
	Title      string `json:"title"`
	Message    string `json:"message"`
	Suggestion string `json:"suggestion,omitempty"`
}

// transportBody says how the commands reach the cluster: the node or the toolbox pod that runs ceph, and why it cannot
// be used.
type transportBody struct {
	// Via is "ssh", or "kubernetes" for the toolbox of a Rook cluster, whose Node is the pod.
	Via string `json:"via"`
	// InsecureTLS: the kubeconfig of a Rook cluster does not check the certificate of the API server.
	InsecureTLS bool   `json:"insecure_tls,omitempty"`
	Node        string `json:"node"`
	// State is "connected", "failed" or "lost".
	State   string            `json:"state"`
	Since   time.Time         `json:"since"`
	Failure *transportFailure `json:"failure,omitempty"`
	// WrongCluster is the fsid that the node reached, when it is not the connection's.
	WrongCluster string `json:"wrong_cluster,omitempty"`
	// Account is the cephx user the commands run as; IsClientAdmin says it is exactly client.admin, which can change the cluster. Other accounts are not checked for what they may do.
	Account       string `json:"account"`
	IsClientAdmin bool   `json:"is_client_admin,omitempty"`
	// Nodes are the names of the nodes in the order they are tried.
	Nodes []string `json:"nodes,omitempty"`
	// Passed are the nodes that were tried and did not answer before Node did, in order.
	Passed []passedNode `json:"passed,omitempty"`
	// BatchesOff is why the commands of the connection run one SSH session each and not in batches (a node that cannot keep
	// temporary files, or has no terminal for the script); absent when they run in batches.
	BatchesOff string `json:"batches_off,omitempty"`
}

type passedNode struct {
	Node    string `json:"node"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

func (t *transportBody) key() string {
	if t == nil {
		return ""
	}
	failure := ""
	if t.Failure != nil {
		failure = t.Failure.Class + t.Failure.Message
	}
	key := t.Via + "|" + strconv.FormatBool(t.InsecureTLS) + "|" + t.Account + "|" + t.Node + "|" + t.State + "|" + t.Since.String() + "|" + failure + "|" + t.WrongCluster + "|" + strings.Join(t.Nodes, ",")
	for _, p := range t.Passed {
		key += "|" + p.Node + "/" + p.Message
	}
	return key + "|" + t.BatchesOff
}

// transportBody is the transport of the session, nil when its runner is a test's or has not tried a node or a pod.
func (s *session) transportBody() *transportBody {
	info := transportOf(s)
	if info == nil || info.node == "" || info.state == "" {
		return nil
	}
	body := &transportBody{Via: info.via, InsecureTLS: info.insecure, Node: info.node, State: info.state, Since: info.since.UTC().Truncate(time.Second), Account: account(s.spec), IsClientAdmin: account(s.spec) == adminAccount, Failure: info.failure}
	if info.mismatch != nil {
		body.WrongCluster = info.mismatch.Actual
	}
	if s.acc != nil {
		body.Nodes = s.acc.NodeNames()
	}
	for _, p := range info.passed {
		body.Passed = append(body.Passed, passedNode{Node: p.Node, Title: p.Title, Message: p.Message})
	}
	body.BatchesOff = info.batchesOff
	return body
}
