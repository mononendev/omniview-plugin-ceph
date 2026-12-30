package cephcmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The output of the real rbd 20.2.5 of the sandbox, sanitized (testdata/real/20.2.5/rbd): every file decodes with the
// decoder of its command, and the values are those the images were made with.
func TestRealRBDOutput(t *testing.T) {
	files, err := filepath.Glob("testdata/real/20.2.5/rbd/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("%v %d", err, len(files))
	}
	img := ImageRef{PoolRef: PoolRef{Pool: "sbpool"}, Image: "x"}
	pool := PoolRef{Pool: "sbpool"}
	decode := map[string]func([]byte) (any, error){
		"namespace_ls":       built(RBDNamespaceLs("sbpool")).DecodeAny,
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
	if used != 64<<20 {
		t.Errorf("du of sbx-fast %d", used)
	}
	if names := got["ls.default"].([]string); len(names) != 5 {
		t.Errorf("ls %v", names)
	}
}

func built[T any](c Command[T], err error) Command[T] {
	if err != nil {
		panic(err)
	}
	return c
}
