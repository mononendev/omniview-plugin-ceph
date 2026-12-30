package cephcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The output of the real rbd of Ceph 18.2.8, 19.2.9 and 20.2.5, sanitized (testdata/real/<version>/rbd): every file
// decodes with the decoder of its command, and the values are those the images were made with.
func TestRealRBDOutput(t *testing.T) {
	for _, tc := range []struct {
		version string
		images  int
		used    uint64
	}{{"18.2.8", 4, 32 << 20}, {"19.2.9", 4, 32 << 20}, {"20.2.5", 5, 64 << 20}} {
		t.Run(tc.version, func(t *testing.T) { realRBD(t, tc.version, tc.images, tc.used) })
	}
}

func realRBD(t *testing.T, version string, images int, wantUsed uint64) {
	files, err := filepath.Glob("testdata/real/" + version + "/rbd/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("%v %d", err, len(files))
	}
	img := ImageRef{PoolRef: PoolRef{Pool: "rbd"}, Image: "x"}
	pool := PoolRef{Pool: "rbd"}
	decode := map[string]func([]byte) (any, error){
		"namespace_ls":       built(RBDNamespaceLs("rbd")).DecodeAny,
		"ls":                 built(RBDLs(pool)).DecodeAny,
		"info":               built(RBDInfoOf(img)).DecodeAny,
		"snap_ls_all":        built(RBDSnapLs(img)).DecodeAny,
		"children_all":       built(RBDChildren(img)).DecodeAny,
		"status":             built(RBDStatusOf(img)).DecodeAny,
		"trash_ls_long":      built(RBDTrashLs(pool)).DecodeAny,
		"du_image":           built(RBDDuOf(img, &RBDInfo{Features: []string{"object-map", "fast-diff"}})).DecodeAny,
		"mirror_pool_status": built(RBDMirrorPoolStatus(pool)).DecodeAny,
	}
	got := map[string]any{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		name := strings.TrimSuffix(filepath.Base(f), ".json")
		kind, _, _ := strings.Cut(name, ".")
		fn, ok := decode[kind]
		if !ok {
			t.Errorf("%s: no decoder", name)
			continue
		}
		v, err := fn(b)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got[name] = v
	}
	fast := got["info.default.sbx-fast"].(*RBDInfo)
	if !fast.FastDiff() || fast.Size != 1<<30 {
		t.Errorf("sbx-fast %+v", fast)
	}
	if plain := got["info.default.sbx-plain"].(*RBDInfo); plain.FastDiff() {
		t.Error("sbx-plain has fast-diff")
	}
	if clone := got["info.default.sbx-clone"].(*RBDInfo); clone.Parent == nil || clone.Parent.Image != "sbx-fast" || clone.Parent.Snapshot != "s1" {
		t.Errorf("clone parent %+v", clone.Parent)
	}
	if trash := got["trash_ls_long.default"].([]RBDTrash); len(trash) != 1 || trash[0].Name != "sbx-trash" || !strings.Contains(trash[0].Deferment(), "2098") {
		t.Errorf("trash %+v", trash)
	}
	if st := got["status.default.sbx-fast"].(*RBDStatus); len(st.Watchers) != 1 {
		t.Errorf("watchers %+v", st)
	}
	if snaps := got["snap_ls_all.default.sbx-fast"].([]RBDSnap); len(snaps) != 1 || snaps[0].Name != "s1" || snaps[0].Protected != "true" || snaps[0].Namespace.Type != "user" {
		t.Errorf("snapshots %+v", snaps)
	}
	if snaps := got["snap_ls_all.default.sbx-plain"].([]RBDSnap); len(snaps) != 1 || snaps[0].Namespace.Type != "mirror" {
		t.Errorf("mirror snapshot %+v", snaps)
	}
	var used uint64
	for _, row := range got["du_image.default.sbx-fast"].(*RBDDu).Images {
		used += row.Used
	}
	if used != wantUsed {
		t.Errorf("du of sbx-fast %d", used)
	}
	if names := got["ls.default"].([]string); len(names) != images {
		t.Errorf("ls %v", names)
	}
}

func built[T any](c Command[T], err error) Command[T] {
	if err != nil {
		panic(err)
	}
	return c
}

// The output of the real radosgw-admin of Ceph 18.2.8, 19.2.9 and 20.2.5, sanitized (testdata/real/<version>/rgw):
// every file decodes with the decoder of its command.
func TestRealRGWOutputDecodes(t *testing.T) {
	ref := BucketRef{Bucket: "b"}
	decode := map[string]func([]byte) (any, error){
		"realm_list": RGWRealmList().DecodeAny, "zonegroup_list": RGWZonegroupList().DecodeAny, "zone_list": RGWZoneList().DecodeAny,
		"bucket_list": RGWBucketList().DecodeAny, "bucket_limit_check": RGWBucketLimitCheck().DecodeAny, "reshard_list": RGWReshardList().DecodeAny,
		"user_list": RGWUserList().DecodeAny, "user_stats": built(RGWUserStatsOf(UserRef{ID: "u"})).DecodeAny,
		"bucket_stats": built(RGWBucketStatsOf(ref)).DecodeAny, "policy": built(RGWBucketPolicyOf(ref)).DecodeAny,
		"instance": built(RGWBucketInstanceOf(ref, "id")).DecodeAny,
	}
	files, err := filepath.Glob("testdata/real/*/rgw/*.json")
	if err != nil || len(files) < 3*30 {
		t.Fatalf("%v %d", err, len(files))
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		kind, _, _ := strings.Cut(filepath.Base(f), ".")
		fn, ok := decode[strings.TrimSuffix(kind, ".json")]
		if !ok {
			t.Errorf("%s: no decoder", f)
			continue
		}
		if _, err := fn(b); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}
