package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	"github.com/omniviewdev/plugin-sdk/pkg/link"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// The kinds of the storage explorer. They are not read with the snapshot of the cluster: nothing is read before a
// person opens a page of the explorer (or an agent calls its read tool), and the kinds serve what those reads found,
// from the store of the session. Their lists are therefore partial by nature, and say so.
const (
	typeRBDImage = "ceph::v1::RBDImage"
	typeS3Bucket = "ceph::v1::S3Bucket"
	typeS3User   = "ceph::v1::S3User"
)

func init() {
	bodyTypes[typeRBDImage] = reflect.TypeFor[imageBody]()
	bodyTypes[typeS3Bucket] = reflect.TypeFor[storage.Bucket]()
	bodyTypes[typeS3User] = reflect.TypeFor[storage.S3User]()
	kinds = append(kinds,
		&kind{
			typ: typeRBDImage, display: "Block Image", plural: "Block Images", noun: "block image", shortNames: []string{"rbd", "image"},
			description: "An RBD image: its size, snapshots, clones, who has it open, and the Proxmox VE or Kubernetes disk it looks like.",
			own:         cephcmd.ProgramRBD,
			// An image names its pool by a key and declares no relationship: the host records a type that declares one from
			// its lists, and says that the type is incomplete while a list is partial, which these lists are by nature (see
			// the comment at the top of the file). The host then ends "Starting graph recording" as stopped on every start.
			// A key is followed without recording, and the host joins it with the pool that holds it.
			keys: []link.KeyField{
				{Kind: link.KindCephRBDImage, Path: "keys.rbd_image"},
				{Kind: link.KindCephPool, Path: "keys.pool", Relationship: string(resource.RelUses)},
			},
			presentation: &resource.TypePresentation{
				Columns: []resource.ColumnHint{
					col("name", "Name", resource.CellKindText, 0, "name"),
					col("pool", "Pool", resource.CellKindText, 0, "pool"),
					col("namespace", "Namespace", resource.CellKindText, 1, "namespace"),
					col("size", "Size", resource.CellKindNumber, 0, "size"),
					col("snapshots", "Snapshots", resource.CellKindNumber, 1, "snapshots"),
				},
				Group: "storage",
			},
		},
		&kind{
			typ: typeS3Bucket, display: "S3 Bucket", plural: "S3 Buckets", noun: "S3 bucket", shortNames: []string{"bucket"},
			description: "A bucket of the object gateway: owner, size, objects, quota, versioning, index shards. Never a key.",
			own:         cephcmd.ProgramRGW,
			presentation: &resource.TypePresentation{
				Columns: []resource.ColumnHint{
					col("name", "Name", resource.CellKindText, 0, "name"),
					col("tenant", "Tenant", resource.CellKindText, 1, "tenant"),
					col("owner", "Owner", resource.CellKindText, 0, "owner"),
					col("bytes", "Size", resource.CellKindNumber, 0, "bytes"),
					col("objects", "Objects", resource.CellKindNumber, 0, "objects"),
				},
				Group: "storage",
			},
		},
		&kind{
			typ: typeS3User, display: "S3 User", plural: "S3 Users", noun: "S3 user", shortNames: []string{"s3user"},
			description: "A user of the object gateway: its buckets and use. Never a key, and nothing that only the key-printing user info gives.",
			own:         cephcmd.ProgramRGW,
			presentation: &resource.TypePresentation{
				Columns: []resource.ColumnHint{
					col("id", "User", resource.CellKindText, 0, "id"),
					col("tenant", "Tenant", resource.CellKindText, 1, "tenant"),
					col("buckets", "Buckets", resource.CellKindNumber, 0, "buckets"),
					col("bytes", "Used", resource.CellKindNumber, 0, "bytes"),
				},
				Group: "storage",
			},
		},
	)
}

// storageStore keeps what the explorer read for each storage kind, by id, until the session ends. The readers put a
// whole list (putList) or one record (putOne); the kinds serve it.
type storageStore struct {
	mu      sync.Mutex
	lists   map[string][]entry // by kind type, sorted by id
	parts   map[string]storage.Part
	version uint64
	changed chan struct{}

	// rbd and rgw are the readers of the two backends (storage_rbd.go, storage_rgw.go), made on first use by
	// readerOf and closed with the session; closed refuses new ones after that. pace is the one pace of their
	// commands, made with the first reader.
	readers sync.Mutex
	pace    *cephcmd.Pace
	rbd     io.Closer
	rgw     io.Closer
	// rbdRelease and rgwRelease are the releases the readers were made for: a reader is made again when it changes.
	rbdRelease, rgwRelease cephcmd.Release
	closed                 bool
}

// storageClock is the clock of the explorer's pace and caches, the real one when nil; tests set one that a wait moves.
var storageClock struct {
	now  func() time.Time
	wait func(context.Context, time.Duration) error
}

// readerOf returns the reader of a program, made with build on first use; build gets the pace of the connection,
// which both readers share. After the session closed it returns errSessionClosed and makes none. A backend asserts
// the type of its own reader.
//
// A reader is made for the release r of the cluster: its commands carry options of the release. When the release
// changes (an upgrade), the old reader is closed and a new one made.
func (st *storageStore) readerOf(p cephcmd.Program, r cephcmd.Release, build func(pace *cephcmd.Pace) io.Closer) (io.Closer, error) {
	st.readers.Lock()
	defer st.readers.Unlock()
	if st.closed {
		return nil, errSessionClosed
	}
	if st.pace == nil {
		st.pace = cephcmd.NewPace(storageClock.now, storageClock.wait)
	}
	slot, rel := &st.rbd, &st.rbdRelease
	if p == cephcmd.ProgramRGW {
		slot, rel = &st.rgw, &st.rgwRelease
	}
	// Only the S3 reader carries options of the release; the rbd reader keeps its caches and its running reads.
	if *slot != nil && *rel != r && p == cephcmd.ProgramRGW {
		_ = (*slot).Close()
		*slot = nil
	}
	if *slot == nil {
		*slot, *rel = build(st.pace), r
	}
	return *slot, nil
}

// closeReaders closes the readers of both backends; the session calls it once it ends.
func (st *storageStore) closeReaders() {
	st.readers.Lock()
	rbd, rgw := st.rbd, st.rgw
	st.rbd, st.rgw, st.closed = nil, nil, true
	st.readers.Unlock()
	for _, r := range []io.Closer{rbd, rgw} {
		if r != nil {
			_ = r.Close()
		}
	}
}

// storageActionDescriptors are the read actions of both backends of the explorer.
func storageActionDescriptors() []sdkaction.Descriptor {
	return append(rbdActionDescriptors(), rgwActionDescriptors()...)
}

// runStorageAction runs a read action of the explorer: each backend says whether the action is its own.
// againParam is the parameter of an explicit "Read again": a number that the page counts up. The readers then read
// anew what is older than storage.AgainAfter, at the pace of the connection.
var againParam = sdkaction.SchemaProperty{Type: sdkaction.SchemaInteger, Minimum: sdkaction.Number("0"), Maximum: sdkaction.Number("1000000"),
	Description: "Set (counted up) when a person asks to read again: answers older than 5 s are read anew instead of kept for a minute."}

func (p *provider) runStorageAction(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, bool, error) {
	ctx, req, err := withoutAgain(ctx, req)
	if err != nil {
		return resource.Value{}, isStorageAction(req.Action), err
	}
	out, handled, err := p.runRBDAction(ctx, s, req)
	if !handled {
		out, handled, err = p.runRGWAction(ctx, s, req)
	}
	if handled && err == nil {
		out, err = stamped(out)
	}
	return out, handled, err
}

// Stamp is in every answer of the explorer: the time of this run of the action, in ms. The host shows no answer that equals the one before (the data
// and the generation stay), so a page that asks again until nothing is left to read could not tell an answer that brought nothing from none. Two runs
// never carry the same stamp, whatever the clock says. The host runs the action for each ask that it takes, and the plugin keeps no answer of an
// action: only the readers keep their lists (storage.TTL), so the stamp of an answer is always new.
type Stamp struct {
	// AnsweredAt is when this run of the action answered, in ms since the epoch; it is not when the cluster was read (part.read_at). Pages never show it.
	AnsweredAt int64 `json:"answered_at"`
}

// stampClock is the clock of the stamps, the real one when nil; the tests of the golden answers fix it.
var stampClock func() time.Time

var lastStamp atomic.Int64

func nextStamp() int64 {
	now := time.Now()
	if stampClock != nil {
		now = stampClock()
	}
	for {
		last := lastStamp.Load()
		next := max(now.UnixMilli(), last+1)
		if lastStamp.CompareAndSwap(last, next) {
			return next
		}
	}
}

// stamped sets answered_at in an answer: the one place where the answers of the explorer get it.
func stamped(v resource.Value) (resource.Value, error) {
	if v.Kind != "map" {
		return v, nil
	}
	members := maps.Clone(v.Map)
	members["answered_at"] = resource.Value{Kind: "int64", Int: strconv.FormatInt(nextStamp(), 10)}
	v.Map = members
	return v, nil
}

func (st *storageStore) init() {
	if st.lists == nil {
		st.lists, st.parts, st.changed = map[string][]entry{}, map[string]storage.Part{}, make(chan struct{})
	}
}

func (st *storageStore) bump() {
	st.version++
	close(st.changed)
	st.changed = make(chan struct{})
}

// putList replaces the list of a kind and its state.
func (st *storageStore) putList(typ string, entries []entry, part storage.Part) {
	entries = slices.Clone(entries)
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.ID, b.ID) })
	st.mu.Lock()
	defer st.mu.Unlock()
	st.init()
	st.lists[typ], st.parts[typ] = entries, part
	st.bump()
}

// putOne adds or replaces one record of a kind, as the page of one object reads it.
func (st *storageStore) putOne(typ string, e entry) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.init()
	list := st.lists[typ]
	i, found := slices.BinarySearchFunc(list, e.ID, func(x entry, id string) int { return strings.Compare(x.ID, id) })
	if found {
		list[i] = e
	} else {
		list = slices.Insert(list, i, e)
	}
	st.lists[typ] = list
	st.bump()
}

// remove drops the records of a kind that a read found gone; the lists and sources of the kind then lose them.
func (st *storageStore) remove(typ string, ids ...string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.init()
	list := st.lists[typ]
	n := len(list)
	for _, id := range ids {
		if i, found := slices.BinarySearchFunc(list, id, func(x entry, id string) int { return strings.Compare(x.ID, id) }); found {
			list = slices.Delete(list, i, i+1)
		}
	}
	if len(list) != n {
		st.lists[typ] = list
		st.bump()
	}
}

// ids returns the ids of the records of a kind.
func (st *storageStore) ids(typ string) []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]string, len(st.lists[typ]))
	for i, e := range st.lists[typ] {
		out[i] = e.ID
	}
	return out
}

// list returns the records of a kind, its state and the version of the store.
func (st *storageStore) list(typ string) ([]entry, storage.Part, uint64, chan struct{}) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.init()
	part, ok := st.parts[typ]
	if !ok {
		part = storage.Part{State: storage.StateNotRead, Reason: "Nothing was read yet: the explorer reads only when its page is opened."}
	}
	return st.lists[typ], part, st.version, st.changed
}

// storageOff says why a program of the explorer is off on the connection, or "" when it is on.
func storageOff(s *session, p cephcmd.Program) string {
	if s.spec.Run.ToolUser(p) != "" {
		return ""
	}
	field := "rbd_user"
	if p == cephcmd.ProgramRGW {
		field = "rgw_user"
	}
	return "The cluster file names no cephx user for " + string(p) + " (run." + field + "), so this part is off. The README shows the user to create, with read-only rights."
}

func storagePartial(reason string) resource.Coverage {
	return resource.Coverage{Kind: "partial", Reason: reason}
}

// storageReason is the coverage reason of a storage list: what the explorer read so far, and the part's state.
func storageReason(s *session, k *kind, part storage.Part) string {
	if off := storageOff(s, k.own); off != "" {
		return off
	}
	reason := "Only what the explorer read since its page was opened."
	if part.Reason != "" {
		reason += " " + part.Reason
	}
	return reason
}

func (k *kind) storageGet(_ context.Context, s *session, req resource.GetRequest) (resource.Record, error) {
	if _, err := s.newest(); err != nil {
		return resource.Record{}, err
	}
	entries, _, _, _ := s.storage.list(k.typ)
	id := req.Reference.Address.ID
	i, found := slices.BinarySearchFunc(entries, id, func(e entry, id string) int { return strings.Compare(e.ID, id) })
	if !found {
		return resource.Record{}, notFound(k, id)
	}
	rec, err := k.record(req.Reference, entries[i])
	rec.Coverage = storagePartial("Read when its page was opened; it is not followed after that.")
	return rec, err
}

func (k *kind) storageEnumerate(_ context.Context, s *session, req resource.EnumerateRequest) (resource.SourcePage, error) {
	if _, err := s.newest(); err != nil {
		return resource.SourcePage{}, err
	}
	entries, part, _, _ := s.storage.list(k.typ)
	ids := scopeIDs(req.Target.Scope)
	if ids != nil {
		entries = slices.DeleteFunc(slices.Clone(entries), func(e entry) bool { return !inScope(ids, e.ID) })
	}
	start := 0
	if req.Cursor != nil {
		start, _ = slices.BinarySearchFunc(entries, *req.Cursor, func(e entry, id string) int { return strings.Compare(e.ID, id) })
		if start < len(entries) && entries[start].ID == *req.Cursor {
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
	// The store holds what the pages read, not every object of the cluster: the count of the cluster is not known.
	// The SDK knows the count kinds exact, estimate and unknown, and refuses a page of any other.
	page := resource.SourcePage{
		Records: records, Count: resource.Count{Kind: "unknown"},
		Coverage: storagePartial(storageReason(s, k, part)), Consistency: "bestEffort",
	}
	if end < len(entries) && end > start {
		next := entries[end-1].ID
		page.NextCursor = &next
	}
	return page, nil
}

// storageSource gives what the store holds, then each record that a later read changed, added or removed.
func (k *kind) storageSource(ctx context.Context, s *session, req resource.SourceRequest, emit resource.SourceEmitter) error {
	ids := scopeIDs(req.Target.Scope)
	if req.Point != nil {
		ids = &[]string{req.Point.ID}
	}
	seen := map[string]seenRecord{}
	first := true
	var version uint64
	for {
		if _, err := s.newest(); err != nil {
			return err
		}
		entries, part, v, changed := s.storage.list(k.typ)
		if first || v != version {
			version = v
			var changes []resource.SourceChange
			var observations []resource.SourceObservation
			next := map[string]seenRecord{}
			for _, e := range entries {
				if !inScope(ids, e.ID) {
					continue
				}
				if prev, ok := seen[e.ID]; ok && bytes.Equal(prev.raw, e.Raw) {
					next[e.ID] = prev
					continue
				}
				rec, err := k.record(reference(req.Target, e.ID), e)
				if err != nil {
					return err
				}
				next[e.ID] = seenRecord{raw: e.Raw, name: e.Name, ref: rec.Reference}
				o := resource.SourceObservation{Record: resource.CompactSourceRecord(rec)}
				if e.Name != "" {
					name := e.Name
					o.DisplayName = &name
				}
				observations = append(observations, o)
				changes = append(changes, resource.SourceChange{Kind: resource.SourceChangeUpsert, Observation: &o})
			}
			coverage := resource.SourceCoverage{
				Enumeration: resource.EnumerationPartial, Consistency: resource.ConsistencyBestEffort,
				Limitations: []string{storageReason(s, k, part)},
			}
			if first {
				if err := emit.Snapshot(ctx, observations); err != nil {
					return err
				}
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
					slices.SortStableFunc(changes, func(a, b resource.SourceChange) int { return strings.Compare(changeID(a), changeID(b)) })
					if err := emit.Changes(ctx, changes, &coverage); err != nil {
						return err
					}
				}
			}
			seen = next
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return errSessionClosed
		case <-changed:
		}
	}
}

// imageBody is the record of an image: the image and its link key.
type imageBody struct {
	storage.Image
	Keys struct {
		RBDImage string `json:"rbd_image"`
		Pool     string `json:"pool"`
	} `json:"keys"`
}

// imageEntry is the entry of an image record. The key ceph.rbd.image is "<fsid>/<pool>[/<namespace>]/<image>"; it is
// empty when the SDK refuses the name (a space at an end).
func imageEntry(fsid string, img storage.Image) (entry, error) {
	b := imageBody{Image: img}
	if img.Readable {
		// A name that fails the checks has no link key: its shown form is no name of the cluster.
		b.Keys.RBDImage = keyValue(link.KindCephRBDImage, fsid, string(imageID(img.Pool, img.Namespace, img.Name)))
		b.Keys.Pool = keyValue(link.KindCephPool, fsid, img.Pool)
	}
	var unknown []string
	if !img.HeaderRead {
		unknown = []string{"size", "snapshots"}
	}
	return jsonEntry(string(b.ID), img.Name, b, unknown...)
}

// bucketEntry is the entry of a bucket record: its size and objects are absent until the stats count them.
func bucketEntry(b storage.Bucket) (entry, error) {
	var unknown []string
	if !b.SizeKnown {
		unknown = []string{"bytes", "objects"}
	}
	return jsonEntry(string(b.ID), b.Name, b, unknown...)
}

// userEntry is the entry of an S3 user record: its use is absent until the stats of the user were read, and its buckets until they are known.
func userEntry(id string, u storage.S3User) (entry, error) {
	var unknown []string
	if !u.StatsRead {
		unknown = []string{"bytes", "objects"}
	}
	if u.Buckets < 0 {
		unknown = append(unknown, "buckets")
	}
	return jsonEntry(id, u.ID, u, unknown...)
}

// recordMayLack names the members that a record leaves out while they are not known: the schema does not require them.
var recordMayLack = map[string][]string{
	typeRBDImage: {"size", "snapshots"},
	typeS3Bucket: {"bytes", "objects"},
	typeS3User:   {"bytes", "objects", "buckets"},
}

// storageBody writes a record of the explorer: a nil slice or map is an empty one, for the schemas have no null.
func storageBody(v any) ([]byte, error) {
	return jsonv2.Marshal(v, json.DefaultOptionsV1(), jsonv2.FormatNilSliceAsNull(false), jsonv2.FormatNilMapAsNull(false))
}

// imageID is the id of an image record.
func imageID(pool, namespace, name string) storage.ImageID {
	if namespace == "" {
		return storage.ImageID(pool + "/" + name)
	}
	return storage.ImageID(pool + "/" + namespace + "/" + name)
}

// bucketID is the id of a bucket record.
func bucketID(tenant, name string) storage.BucketID {
	if tenant == "" {
		return storage.BucketID(name)
	}
	return storage.BucketID(tenant + "/" + name)
}

// jsonEntry is the entry of a bucket or user record. The members in unknown are left out: the host's tables and search
// show a member that is there, and a size that is not known must not read as 0.
func jsonEntry(id, name string, v any, unknown ...string) (entry, error) {
	raw, err := storageBody(v)
	if err != nil {
		return entry{}, err
	}
	if len(unknown) > 0 {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(raw, &members); err != nil {
			return entry{}, err
		}
		for _, name := range unknown {
			delete(members, name)
		}
		if raw, err = json.Marshal(members); err != nil {
			return entry{}, err
		}
	}
	return entry{ID: id, Raw: raw, Name: name}, nil
}

func isStorageAction(a string) bool {
	switch a {
	case actionStorageImages, actionStorageImage, actionStorageBuckets, actionStorageBucket, actionStorageUsers:
		return true
	}
	return false
}

// withoutAgain takes the parameter again out of the input of a storage action, and marks ctx when it is above 0.
func withoutAgain(ctx context.Context, req resource.ActionRequest) (context.Context, resource.ActionRequest, error) {
	if !isStorageAction(req.Action) || req.Input.Kind == "" || req.Input.Kind == "null" {
		return ctx, req, nil
	}
	native, err := resource.NativeFromValue(req.Input)
	params, ok := native.(map[string]any)
	if err != nil || !ok {
		return ctx, req, nil
	}
	v, present := params["again"]
	if !present {
		return ctx, req, nil
	}
	var n float64
	switch x := v.(type) {
	case int64:
		n = float64(x)
	case uint64:
		n = float64(x)
	case float64:
		n = x
	default:
		n = -1
	}
	if n < 0 || n != float64(int64(n)) {
		return ctx, req, invalidInput("again", "A whole number of 0 or more.")
	}
	rest := make(map[string]any, len(params)-1)
	for k, x := range params {
		if k != "again" {
			rest[k] = x
		}
	}
	if req.Input, err = resource.ValueFromNative(rest); err != nil {
		return ctx, req, err
	}
	if n > 0 {
		ctx = storage.WithAgain(ctx)
	}
	return ctx, req, nil
}
