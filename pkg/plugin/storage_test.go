package plugin

import (
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/omniviewdev/plugin-sdk/pkg/link"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

const storageFSID = "6d8c3a1e-1f2b-4c3d-8e9f-0a1b2c3d4e5f"

// The storage kinds are never read when a connection starts: the host would otherwise acquire them at once.
func TestStorageKindsAreNotAcquiredOnConnect(t *testing.T) {
	for _, typ := range []string{typeRBDImage, typeS3Bucket, typeS3User} {
		k, ok := kindByType(typ)
		if !ok {
			t.Fatalf("%s is not registered", typ)
		}
		if rt := k.resourceType(storageFSID); rt.AcquireOnConnect {
			t.Errorf("%s is acquired on connect", typ)
		}
	}
	pool, _ := kindByType(typePool)
	if !pool.resourceType(storageFSID).AcquireOnConnect {
		t.Error("the pools are no longer acquired on connect")
	}
}

func TestImageRecordHoldsTheLinkKey(t *testing.T) {
	for _, tc := range []struct {
		pool, ns, name, id, key string
	}{
		{"vms", "", "vm-100-disk-0", "vms/vm-100-disk-0", storageFSID + "/vms/vm-100-disk-0"},
		{"k8s", "csi", "csi-vol-1", "k8s/csi/csi-vol-1", storageFSID + "/k8s/csi/csi-vol-1"},
	} {
		img := storage.Image{ID: imageID(tc.pool, tc.ns, tc.name), Pool: tc.pool, Namespace: tc.ns, Name: tc.name, Readable: true}
		e, err := imageEntry(storageFSID, img)
		if err != nil || e.ID != tc.id {
			t.Fatalf("%v %v", e.ID, err)
		}
		var body struct {
			Keys struct {
				RBDImage string `json:"rbd_image"`
			} `json:"keys"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(e.Raw, &body); err != nil || body.Keys.RBDImage != tc.key || body.Name != tc.name {
			t.Errorf("%s: %+v %v", tc.id, body, err)
		}
	}
}

// A record of the explorer is what its schema says, also when its lists are empty and it has no parent.
func TestStorageBodiesFollowTheirSchemas(t *testing.T) {
	img, err := imageEntry(storageFSID, storage.Image{ID: "vms/a", Pool: "vms", Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := jsonEntry("photos", "photos", storage.Bucket{ID: "photos", Name: "photos"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := jsonEntry("alice", "alice", storage.S3User{ID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	for typ, e := range map[string]entry{typeRBDImage: img, typeS3Bucket: b, typeS3User: u} {
		document, ok := schemaDocument(typ)
		if !ok {
			t.Fatalf("no schema for %s", typ)
		}
		var schema map[string]any
		var body any
		if err := json.Unmarshal(document, &schema); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(e.Raw, &body); err != nil {
			t.Fatal(err)
		}
		if problem := conforms(schema, body, typ); problem != "" {
			t.Error(problem)
		}
	}
}

// The ids of the records are the contract of the pages and the agents: pool[/namespace]/image, [tenant/]bucket.
func TestStorageRecordIDs(t *testing.T) {
	if imageID("vms", "", "a") != "vms/a" || imageID("vms", "k8s", "a") != "vms/k8s/a" {
		t.Error("image ids")
	}
	if bucketID("", "photos") != "photos" || bucketID("acme", "photos") != "acme/photos" {
		t.Error("bucket ids")
	}
}

func TestStorageStoreKeepsWhatWasRead(t *testing.T) {
	var st storageStore
	if list, part, _, _ := st.list(typeRBDImage); len(list) != 0 || part.State != storage.StateNotRead {
		t.Fatalf("an empty store: %v %+v", list, part)
	}
	_, _, v0, changed := st.list(typeRBDImage)
	st.putList(typeRBDImage, []entry{{ID: "b"}, {ID: "a"}}, storage.Part{State: storage.StatePartial, Reason: "pool x denied"})
	select {
	case <-changed:
	default:
		t.Error("a put did not wake the watchers")
	}
	st.putOne(typeRBDImage, entry{ID: "c", Raw: []byte(`{}`)})
	st.putOne(typeRBDImage, entry{ID: "a", Raw: []byte(`{"x":1}`)})
	list, part, v, _ := st.list(typeRBDImage)
	if v <= v0 || len(list) != 3 || list[0].ID != "a" || string(list[0].Raw) != `{"x":1}` || list[2].ID != "c" || part.State != storage.StatePartial {
		t.Errorf("%v %+v %d", list, part, v)
	}
	if other, _, _, _ := st.list(typeS3Bucket); len(other) != 0 {
		t.Error("the kinds share a list")
	}
}

type countCloser struct{ closed int }

func (c *countCloser) Close() error { c.closed++; return nil }

// Each backend has one reader per session, made on first use and closed with the session; none after that.
func TestStorageReadersLiveWithTheSession(t *testing.T) {
	var st storageStore
	rbd, rgw := &countCloser{}, &countCloser{}
	made := 0
	var paces []*cephcmd.Pace
	for range 3 {
		r, err := st.readerOf(cephcmd.ProgramRBD, cephcmd.Squid, func(p *cephcmd.Pace) io.Closer { made++; paces = append(paces, p); return rbd })
		if err != nil || r != rbd {
			t.Fatalf("%v %v", r, err)
		}
	}
	if r, _ := st.readerOf(cephcmd.ProgramRGW, cephcmd.Squid, func(p *cephcmd.Pace) io.Closer { made++; paces = append(paces, p); return rgw }); r != rgw || made != 2 {
		t.Fatalf("readers made %d times", made)
	}
	// Both programs take one pace: 30 commands a minute on the connection, not 30 each.
	if paces[0] == nil || paces[0] != paces[1] {
		t.Error("the readers have two paces")
	}
	st.closeReaders()
	if rbd.closed != 1 || rgw.closed != 1 {
		t.Errorf("closed %d and %d times", rbd.closed, rgw.closed)
	}
	if _, err := st.readerOf(cephcmd.ProgramRBD, cephcmd.Squid, func(*cephcmd.Pace) io.Closer { made++; return rbd }); err == nil || made != 2 {
		t.Error("a reader was made after the session closed")
	}
	st.closeReaders()
	if rbd.closed != 1 {
		t.Error("a reader was closed twice")
	}
}

func TestStorageOffWithoutItsUser(t *testing.T) {
	s := &session{spec: connections.Spec{Run: connections.Run{User: "ro", RBDUser: "ro-rbd"}}}
	if storageOff(s, cephcmd.ProgramRBD) != "" {
		t.Error("rbd is off with rbd_user")
	}
	if off := storageOff(s, cephcmd.ProgramRGW); !strings.Contains(off, "rgw_user") {
		t.Errorf("rgw: %q", off)
	}
}

// A reader is made for the release of the cluster: after an upgrade the old one is closed and a new one made, whose
// commands carry the options of the new release.
func TestAStorageReaderFollowsTheRelease(t *testing.T) {
	var st storageStore
	first, second := &countCloser{}, &countCloser{}
	if r, _ := st.readerOf(cephcmd.ProgramRGW, cephcmd.Squid, func(*cephcmd.Pace) io.Closer { return first }); r != first {
		t.Fatal(r)
	}
	if r, _ := st.readerOf(cephcmd.ProgramRGW, cephcmd.Squid, func(*cephcmd.Pace) io.Closer { return second }); r != first {
		t.Fatal("a reader was made again for the same release")
	}
	if r, _ := st.readerOf(cephcmd.ProgramRGW, cephcmd.Tentacle, func(*cephcmd.Pace) io.Closer { return second }); r != second || first.closed != 1 {
		t.Fatalf("after an upgrade: %v, old closed %d times", r, first.closed)
	}
	// The rbd reader carries no option of a release: an upgrade keeps it, its caches and its running reads.
	rbdFirst := &countCloser{}
	_, _ = st.readerOf(cephcmd.ProgramRBD, cephcmd.Squid, func(*cephcmd.Pace) io.Closer { return rbdFirst })
	if r, _ := st.readerOf(cephcmd.ProgramRBD, cephcmd.Tentacle, func(*cephcmd.Pace) io.Closer { return &countCloser{} }); r != rbdFirst || rbdFirst.closed != 0 {
		t.Fatalf("the rbd reader was made again: %v, closed %d times", r, rbdFirst.closed)
	}
	st.closeReaders()
}

// The host records a type that declares a relationship from the lists it makes, and says that the type is incomplete
// when a list is partial. The lists of the explorer are partial by nature (only what the pages read, and nothing at all
// before a page was opened), so a recorded relationship would make the host's "Starting graph recording" end as
// stopped on every start (Omniview 0.37.0, measured). The explorer's kinds hold keys, which the host follows without
// recording: an image names its pool by a key, not by a relationship.
func TestStorageKindsDeclareNoRecordedRelationship(t *testing.T) {
	h := newHarness(t)
	for _, typ := range []string{typeRBDImage, typeS3Bucket, typeS3User} {
		rels, err := h.provider.GetRelationships(context.Background(), resource.AccessRoute{}, typ)
		if err != nil || len(rels) != 0 {
			t.Errorf("%s declares relationships %v (%v)", typ, rels, err)
		}
	}
	k, _ := kindByType(typeRBDImage)
	want := link.KeyField{Kind: link.KindCephPool, Path: "keys.pool", Relationship: string(resource.RelUses)}
	if !slices.Contains(k.resourceType(storageFSID).Keys, want) {
		t.Errorf("an image does not name its pool by a key: %+v", k.resourceType(storageFSID).Keys)
	}
}

// The key of the pool an image names is the key the pool record holds, so that the host joins them.
func TestImageNamesItsPoolByTheKeyThePoolHolds(t *testing.T) {
	e, err := imageEntry(storageFSID, storage.Image{ID: "k8s/csi/a", Pool: "k8s", Namespace: "csi", Name: "a", Readable: true})
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Keys struct {
			Pool string `json:"pool"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(e.Raw, &body); err != nil || body.Keys.Pool != keyValue(link.KindCephPool, storageFSID, "k8s") || body.Keys.Pool == "" {
		t.Errorf("%+v %v", body, err)
	}
}

// The host shows these members in its own tables and search. A size that is not known is absent from the record, never 0 (the pages of the plugin
// say "Not read yet" and "Not known"); the schema says the member may be absent.
func TestRecordsLeaveOutWhatIsNotKnown(t *testing.T) {
	has := func(e entry, names ...string) []bool {
		var m map[string]any
		if err := json.Unmarshal(e.Raw, &m); err != nil {
			t.Fatal(err)
		}
		out := make([]bool, len(names))
		for i, n := range names {
			_, out[i] = m[n]
		}
		return out
	}
	img := storage.Image{ID: "vms/a", Pool: "vms", Name: "a", Readable: true}
	e, _ := imageEntry(storageFSID, img)
	if got := has(e, "size", "snapshots", "name"); got[0] || got[1] || !got[2] {
		t.Errorf("an image without a header: %v", got)
	}
	img.HeaderRead, img.Size = true, 0
	e, _ = imageEntry(storageFSID, img)
	if got := has(e, "size", "snapshots"); !got[0] || !got[1] {
		t.Errorf("an image with a header (an empty one is 0): %v", got)
	}
	b := storage.Bucket{ID: "b", Name: "b"}
	e, _ = bucketEntry(b)
	if got := has(e, "bytes", "objects"); got[0] || got[1] {
		t.Errorf("a bucket without stats: %v", got)
	}
	b.StatsRead, b.SizeKnown = true, true
	e, _ = bucketEntry(b)
	if got := has(e, "bytes", "objects"); !got[0] || !got[1] {
		t.Errorf("a bucket with counted stats: %v", got)
	}
	b.SizeKnown = false
	e, _ = bucketEntry(b)
	if got := has(e, "bytes", "objects"); got[0] || got[1] {
		t.Errorf("an indexless bucket: %v", got)
	}
	e, _ = userEntry("a", storage.S3User{ID: "a", Buckets: -1})
	if got := has(e, "bytes", "objects"); got[0] || got[1] {
		t.Errorf("a user without stats: %v", got)
	}
	if got := has(e, "buckets"); got[0] {
		t.Errorf("a user whose buckets are not known (-1): %v", got)
	}
	e, _ = userEntry("a", storage.S3User{ID: "a", Buckets: 0, StatsRead: true})
	if got := has(e, "buckets"); !got[0] {
		t.Errorf("a user with no bucket (0 is known): %v", got)
	}
	e, _ = userEntry("a", storage.S3User{ID: "a", StatsRead: true})
	if got := has(e, "bytes", "objects"); !got[0] || !got[1] {
		t.Errorf("a user with stats: %v", got)
	}
	// Both shapes follow the schema of the record.
	for typ, raw := range map[string]entry{typeS3Bucket: mustEntry(t)(bucketEntry(storage.Bucket{ID: "b"})), typeRBDImage: mustEntry(t)(imageEntry(storageFSID, storage.Image{ID: "a/b", Pool: "a", Name: "b"}))} {
		document, _ := schemaDocument(typ)
		var schema map[string]any
		var body any
		_ = json.Unmarshal(document, &schema)
		_ = json.Unmarshal(raw.Raw, &body)
		if problem := conforms(schema, body, typ); problem != "" {
			t.Error(problem)
		}
	}
}

func mustEntry(t *testing.T) func(entry, error) entry {
	return func(e entry, err error) entry {
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
}
