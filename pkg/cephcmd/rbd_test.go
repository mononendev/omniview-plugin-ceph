package cephcmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func rbdFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "rbd", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rbdImageRef(t *testing.T) ImageRef {
	t.Helper()
	img, err := NewImageRef(PoolRef{Pool: "rbd"}, "vm-100-disk-0")
	must(t, err)
	return img
}

// Every fixture says where it comes from and how far to trust it, and every entry has its file.
func TestRBDFixturesNameTheirSource(t *testing.T) {
	var sources map[string]json.RawMessage
	if err := json.Unmarshal(rbdFixture(t, "sources.json"), &sources); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join("testdata", "rbd", "*.json"))
	must(t, err)
	seen := map[string]bool{}
	for _, f := range files {
		name := filepath.Base(f)
		if name == "sources.json" {
			continue
		}
		seen[name] = true
		raw, ok := sources[name]
		if !ok {
			t.Errorf("%s has no entry in sources.json", name)
			continue
		}
		var e struct{ Source, Releases, Confidence string }
		if err := json.Unmarshal(raw, &e); err != nil || e.Source == "" || e.Releases == "" || !strings.Contains(e.Confidence, ":") {
			t.Errorf("%s: incomplete entry %s %v", name, raw, err)
		}
	}
	for name := range sources {
		if name != "_about" && !seen[name] {
			t.Errorf("sources.json names %s, which does not exist", name)
		}
	}
}

func TestRBDDecodeLists(t *testing.T) {
	ls, _ := RBDLs(PoolRef{Pool: "rbd"})
	names, err := ls.Decode(rbdFixture(t, "ls.json"))
	if err != nil || len(names) != 5 || names[0] != "base-9000-disk-0" {
		t.Fatalf("ls %v %v", names, err)
	}
	if names, err = ls.Decode(rbdFixture(t, "ls_empty.json")); err != nil || names == nil || len(names) != 0 {
		t.Fatalf("an empty pool is an empty list, not null: %#v %v", names, err)
	}
	nsl, _ := RBDNamespaceLs("rbd")
	nss, err := nsl.Decode(rbdFixture(t, "namespace_ls.json"))
	if err != nil || len(nss) != 2 || nss[1].Name != "tenant-a" {
		t.Fatalf("namespace ls %v %v", nss, err)
	}
}

func TestRBDDecodeInfo(t *testing.T) {
	c, _ := RBDInfoOf(rbdImageRef(t))
	info, err := c.Decode(rbdFixture(t, "info.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "vm-100-disk-0" || info.ID != "5f2c1e7a8b9d" || info.Size != 32<<30 || info.ObjectSize != 4<<20 || info.SnapshotCount != 2 ||
		info.Format != 2 || info.Parent != nil || info.Mirroring != nil || info.SnapshotLimit != nil || info.StripeUnit != nil || !info.FastDiff() {
		t.Errorf("%+v", info)
	}
	if info.Created != "Mon Oct  9 08:15:41 2023" {
		t.Errorf("times stay as rbd writes them: %q", info.Created)
	}

	info, err = c.Decode(rbdFixture(t, "info_clone_mirrored.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.DataPool != "ec-data" || info.Group != "rbd/csi/consistency-1" || info.SnapshotLimit == nil || *info.SnapshotLimit != 16 ||
		*info.StripeUnit != 65536 || *info.StripeCount != 8 || info.OpFeatures[0] != "clone-child" {
		t.Errorf("%+v", info)
	}
	if p := info.Parent; p == nil || p.Pool != "rbd" || p.Namespace != "csi" || p.Image != "csi-snap-3d2c1b0a" || p.Snapshot != "snap" || !p.Trash || p.Overlap != 10<<30 {
		t.Errorf("parent %+v", info.Parent)
	}
	if m := info.Mirroring; m == nil || m.Mode != "journal" || m.State != "enabled" || !m.Primary || m.GlobalID == "" {
		t.Errorf("mirroring %+v", info.Mirroring)
	}
	if info.FastDiff() {
		t.Error("an image with both maps flagged invalid has no fast-diff to use")
	}

	info, err = c.Decode(rbdFixture(t, "info_format1.json"))
	if err != nil || info.Format != 1 || info.ID != "" || len(info.Features) != 0 || info.FastDiff() {
		t.Errorf("format 1 %+v %v", info, err)
	}
}

func TestRBDDecodeSnapshots(t *testing.T) {
	c, _ := RBDSnapLs(rbdImageRef(t))
	snaps, err := c.Decode(rbdFixture(t, "snap_ls_all.json"))
	if err != nil || len(snaps) != 4 {
		t.Fatalf("%v %v", snaps, err)
	}
	for i, want := range []struct{ typ, protected string }{{"user", "true"}, {"trash", "false"}, {"mirror", "false"}, {"group", "false"}} {
		if snaps[i].Namespace.Type != want.typ || snaps[i].Protected != want.protected {
			t.Errorf("snapshot %d: %+v", i, snaps[i])
		}
	}
	if snaps[0].ID != 4 || snaps[0].Size != 32<<30 || snaps[0].Name != "before-upgrade" || snaps[3].Timestamp != "" {
		t.Errorf("%+v", snaps)
	}
	if snaps[1].Namespace.OriginalName != "old-snap" || snaps[2].Namespace.State != "primary" {
		t.Errorf("namespace members %+v %+v", snaps[1].Namespace, snaps[2].Namespace)
	}
	reef, err := c.Decode(rbdFixture(t, "snap_ls_all_reef.json"))
	if err != nil || len(reef) != 3 || reef[2].Namespace.Type != "Unknown" {
		t.Errorf("reef %v %v", reef, err)
	}
	empty, err := c.Decode(rbdFixture(t, "snap_ls_all_empty.json"))
	if err != nil || empty == nil || len(empty) != 0 {
		t.Errorf("empty %#v %v", empty, err)
	}
}

func TestRBDDecodeChildrenStatusTrash(t *testing.T) {
	ch, _ := RBDChildren(rbdImageRef(t))
	kids, err := ch.Decode(rbdFixture(t, "children_all.json"))
	if err != nil || len(kids) != 3 || kids[1].Namespace != "tenant-a" || kids[1].Image != "clone-1" || !kids[2].Trash || kids[2].Image != "" || kids[2].ID != "deadbeef01" {
		t.Errorf("children %+v %v", kids, err)
	}

	st, _ := RBDStatusOf(rbdImageRef(t))
	s, err := st.Decode(rbdFixture(t, "status.json"))
	if err != nil || len(s.Watchers) != 2 || s.Watchers[0].Address != "192.0.2.11:0/1234567890" || s.Watchers[0].Client != 4182 || s.Watchers[0].Cookie != 139874123456789 || s.Migration != nil {
		t.Errorf("status %+v %v", s, err)
	}
	if s, err = st.Decode(rbdFixture(t, "status_none.json")); err != nil || s.Watchers == nil || len(s.Watchers) != 0 {
		t.Errorf("no watchers %#v %v", s, err)
	}
	s, err = st.Decode(rbdFixture(t, "status_migration.json"))
	if err != nil || s.Migration == nil || s.Migration.State != "executing" || s.Migration.SourcePool != "old" || s.Migration.DestPool != "new" || s.Migration.StateText != "3% complete" {
		t.Errorf("migration %+v %v", s, err)
	}

	tr, _ := RBDTrashLs(PoolRef{Pool: "rbd"})
	trash, err := tr.Decode(rbdFixture(t, "trash_ls_long.json"))
	if err != nil || len(trash) != 3 {
		t.Fatalf("trash %v %v", trash, err)
	}
	if trash[0].Source != "USER" || trash[0].Deferment() != "Wed Dec 30 11:00:00 2026" {
		t.Errorf("a trashed image in its deferment: %+v", trash[0])
	}
	if trash[1].Source != "USER_PARENT" || trash[1].Deferment() != "" || trash[1].Parent == nil || trash[1].Parent.Namespace != "csi" || trash[2].Deferment() != "" {
		t.Errorf("expired entries: %+v %+v", trash[1], trash[2])
	}
}

func TestRBDDecodeDuAndMirror(t *testing.T) {
	info := &RBDInfo{Features: []string{"layering", "object-map", "fast-diff"}}
	du, err := RBDDuOf(rbdImageRef(t), info)
	must(t, err)
	d, err := du.Decode(rbdFixture(t, "du_image.json"))
	if err != nil || len(d.Images) != 3 {
		t.Fatalf("du %v %v", d, err)
	}
	if d.TotalProvisioned != nil || d.TotalUsed != nil {
		t.Error("rbd du of one image prints no totals: the decoder must not make some up")
	}
	if head := d.Images[2]; head.Snapshot != "" || head.Used != 2<<30 || head.Provisioned != 32<<30 || d.Images[0].SnapshotID != 4 || d.Images[1].Snapshot != "nightly" {
		t.Errorf("%+v", d.Images)
	}
	if d, err = du.Decode(rbdFixture(t, "du_pool.json")); err != nil || d.TotalUsed == nil || *d.TotalUsed != 2<<30 {
		t.Errorf("du of a pool %+v %v", d, err)
	}

	ms, _ := RBDMirrorPoolStatus(PoolRef{Pool: "rbd"})
	m, err := ms.Decode(rbdFixture(t, "mirror_pool_status.json"))
	if err != nil || m.Summary.Health != "WARNING" || m.Summary.DaemonHealth != "OK" || m.Summary.States["replaying"] != 3 || m.Summary.States["error"] != 1 {
		t.Errorf("mirror %+v %v", m, err)
	}
}

// A release may add members; the decoders read what they know and leave the rest.
func TestRBDDecodersIgnoreAddedMembers(t *testing.T) {
	add := func(t *testing.T, name, member string) []byte {
		t.Helper()
		b := rbdFixture(t, name)
		s := strings.TrimSpace(string(b))
		i := strings.LastIndex(s, "}")
		if strings.HasPrefix(s, "[") {
			i = strings.Index(s, "}") // the first element
		}
		return []byte(s[:i] + `,"added_in_a_later_release":` + member + s[i:])
	}
	img := rbdImageRef(t)
	info, _ := RBDInfoOf(img)
	snap, _ := RBDSnapLs(img)
	kids, _ := RBDChildren(img)
	st, _ := RBDStatusOf(img)
	tr, _ := RBDTrashLs(PoolRef{Pool: "rbd"})
	ns, _ := RBDNamespaceLs("rbd")
	du, _ := RBDDuOf(img, &RBDInfo{Features: []string{"object-map", "fast-diff"}})
	ms, _ := RBDMirrorPoolStatus(PoolRef{Pool: "rbd"})
	for _, tc := range []struct {
		fixture string
		cmd     AnyCommand
	}{
		{"info.json", info}, {"info_clone_mirrored.json", info}, {"snap_ls_all.json", snap}, {"children_all.json", kids}, {"status.json", st},
		{"trash_ls_long.json", tr}, {"namespace_ls.json", ns}, {"du_image.json", du}, {"mirror_pool_status.json", ms},
	} {
		for _, member := range []string{`1`, `"x"`, `{"a":[1,2]}`, `[{"b":null}]`, `true`} {
			if _, err := tc.cmd.DecodeAny(add(t, tc.fixture, member)); err != nil {
				t.Errorf("%s with a new member %s: %v", tc.fixture, member, err)
			}
		}
	}
}

// A member of the wrong type is a malformed answer, with the place of the member, and never a zero.
func TestRBDDecodersRefuseWrongTypes(t *testing.T) {
	img := rbdImageRef(t)
	info, _ := RBDInfoOf(img)
	snap, _ := RBDSnapLs(img)
	kids, _ := RBDChildren(img)
	st, _ := RBDStatusOf(img)
	tr, _ := RBDTrashLs(PoolRef{Pool: "rbd"})
	ns, _ := RBDNamespaceLs("rbd")
	ls, _ := RBDLs(PoolRef{Pool: "rbd"})
	du, _ := RBDDuOf(img, &RBDInfo{Features: []string{"object-map", "fast-diff"}})
	ms, _ := RBDMirrorPoolStatus(PoolRef{Pool: "rbd"})
	for _, tc := range []struct {
		name    string
		cmd     AnyCommand
		fixture string
		from    string
		to      string
		path    string
	}{
		{"size as text", info, "info.json", `"size":34359738368`, `"size":"34359738368"`, "size"},
		{"negative size", info, "info.json", `"size":34359738368`, `"size":-1`, "size"},
		{"fractional objects", info, "info.json", `"objects":8192`, `"objects":8192.5`, "objects"},
		{"features as one string", info, "info.json", `"features":["layering"`, `"features":"layering","x":["layering"`, "features"},
		{"flags with a number", info, "info.json", `"flags":[]`, `"flags":[1]`, "flags"},
		{"name as number", info, "info.json", `"name":"vm-100-disk-0"`, `"name":100`, "name"},
		{"mirroring as list", info, "info_clone_mirrored.json", `"mirroring":{"mode":"journal","state":"enabled","global_id":"b8f0a1de-0f0a-4a60-93d8-5d7e4c0a1b2c","primary":true}`, `"mirroring":[]`, "mirroring"},
		{"overlap as text", info, "info_clone_mirrored.json", `"overlap":10737418240`, `"overlap":"all"`, "parent.overlap"},
		{"primary as text", info, "info_clone_mirrored.json", `"primary":true`, `"primary":"yes"`, "mirroring.primary"},
		{"limit as text", info, "info_clone_mirrored.json", `"snapshot_limit":16`, `"snapshot_limit":"16"`, "snapshot_limit"},
		{"snap id as text", snap, "snap_ls_all.json", `"id":4`, `"id":"4"`, "[0].id"},
		{"protected as bool", snap, "snap_ls_all.json", `"protected":"true"`, `"protected":true`, "[0].protected"},
		{"namespace as text", snap, "snap_ls_all.json", `"namespace":{"type":"user"}`, `"namespace":"user"`, "[0].namespace"},
		{"trash flag as text", kids, "children_all.json", `"trash":false}`, `"trash":"no"}`, "[0].trash"},
		{"watchers as object", st, "status_none.json", `"watchers":[]`, `"watchers":{}`, "watchers"},
		{"client as text", st, "status.json", `"client":4182`, `"client":"4182"`, "watchers[0].client"},
		{"cookie negative", st, "status.json", `"cookie":139874123456789`, `"cookie":-5`, "watchers[0].cookie"},
		{"address as number", st, "status.json", `"address":"192.0.2.11:0/1234567890"`, `"address":192`, "watchers[0].address"},
		{"deleted_at as number", tr, "trash_ls_long.json", `"deleted_at":"Mon Dec 28 11:00:00 2026"`, `"deleted_at":1798455600`, "[0].deleted_at"},
		{"trash status as object", tr, "trash_ls_long.json", `"status":"protected until Wed Dec 30 11:00:00 2026"`, `"status":{}`, "[0].status"},
		{"namespace name as number", ns, "namespace_ls.json", `"name":"csi"`, `"name":1`, "[0].name"},
		{"name in ls as number", ls, "ls.json", `"vm-100-disk-0"`, `100`, "[2]"},
		{"used as text", du, "du_image.json", `"used_size":2147483648`, `"used_size":"2147483648"`, "images[2].used_size"},
		{"total as text", du, "du_pool.json", `"total_used_size":2147483648`, `"total_used_size":"x"`, "total_used_size"},
		{"states as list", ms, "mirror_pool_status.json", `"states":{"replaying":3,"error":1,"stopped":2}`, `"states":[3,1,2]`, "summary.states"},
		{"state count as text", ms, "mirror_pool_status.json", `"replaying":3`, `"replaying":"3"`, "summary.states"},
		{"health as number", ms, "mirror_pool_status.json", `"health":"WARNING"`, `"health":2`, "summary.health"},
	} {
		raw := string(rbdFixture(t, tc.fixture))
		if !strings.Contains(raw, tc.from) {
			t.Fatalf("%s: the fixture has no %s", tc.name, tc.from)
		}
		_, err := tc.cmd.DecodeAny([]byte(strings.Replace(raw, tc.from, tc.to, 1)))
		var e *Error
		if err == nil {
			t.Errorf("%s: decoded", tc.name)
			continue
		}
		if !errors.As(err, &e) || e.Kind != KindMalformed {
			t.Errorf("%s: %v is not a malformed answer", tc.name, err)
			continue
		}
		if tc.path != "" && !strings.Contains(e.Path, tc.path) {
			t.Errorf("%s: the place is %q, want it to hold %q", tc.name, e.Path, tc.path)
		}
	}
}

// A truncated or empty answer is malformed, not an empty list.
func TestRBDDecodersRefuseTruncatedOutput(t *testing.T) {
	img := rbdImageRef(t)
	info, _ := RBDInfoOf(img)
	ls, _ := RBDLs(PoolRef{Pool: "rbd"})
	for _, b := range []string{"", " ", `{"name":"a"`, `["a",`, `["a"] ["b"]`, `<html>`} {
		if _, err := info.Decode([]byte(b)); err == nil {
			t.Errorf("info decoded %q", b)
		}
		if _, err := ls.Decode([]byte(b)); err == nil {
			t.Errorf("ls decoded %q", b)
		}
	}
}

// An object where a list is expected, and a list where an object is, is malformed.
func TestRBDDecodersRefuseWrongShape(t *testing.T) {
	img := rbdImageRef(t)
	info, _ := RBDInfoOf(img)
	st, _ := RBDStatusOf(img)
	snap, _ := RBDSnapLs(img)
	kids, _ := RBDChildren(img)
	tr, _ := RBDTrashLs(PoolRef{Pool: "rbd"})
	ls, _ := RBDLs(PoolRef{Pool: "rbd"})
	ns, _ := RBDNamespaceLs("rbd")
	for _, c := range []AnyCommand{snap, kids, tr, ls, ns} {
		if _, err := c.DecodeAny([]byte(`{"images":[]}`)); err == nil {
			t.Errorf("%s: an object decoded as a list", c.Name())
		}
	}
	for _, c := range []AnyCommand{info, st} {
		if _, err := c.DecodeAny([]byte(`[]`)); err == nil {
			t.Errorf("%s: a list decoded as an object", c.Name())
		}
	}
}
