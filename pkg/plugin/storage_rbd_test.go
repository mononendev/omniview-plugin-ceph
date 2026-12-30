package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/rbdread"
)

// rbdFake is an rbd tool with a few images in the pool "vms".
type rbdFake struct {
	mu    sync.Mutex
	calls []string
	// exit and stderr make every command fail.
	exit   int
	stderr string
	// gone: the image that rbd info does not find; names, when set, is what rbd ls prints.
	gone  string
	names string
	// denied: the commands (their words) that cephx refuses.
	denied map[string]bool
}

func (f *rbdFake) Close() error { return nil }

func (f *rbdFake) Run(_ context.Context, v cephcmd.Vector, _ cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	rest := argv[7 : len(argv)-2]
	var words []string
	opts := map[string]string{}
	for i := 0; i < len(rest); i++ {
		if strings.HasPrefix(rest[i], "--") && rest[i] != "--all" && rest[i] != "--long" {
			opts[rest[i]] = rest[i+1]
			i++
		} else {
			words = append(words, rest[i])
		}
	}
	cmd := strings.Join(words, " ")
	f.mu.Lock()
	f.calls = append(f.calls, cmd+" "+opts["--image"])
	f.mu.Unlock()
	if f.exit != 0 {
		return cephcmd.Output{ExitCode: f.exit, Stderr: []byte(f.stderr)}, nil
	}
	if f.denied[cmd] {
		return cephcmd.Output{ExitCode: 13, Stderr: []byte("(13) Permission denied")}, nil
	}
	switch cmd {
	case "namespace ls":
		return cephcmd.Output{Stdout: []byte(`[]`)}, nil
	case "ls":
		f.mu.Lock()
		names := f.names
		f.mu.Unlock()
		if names != "" {
			return cephcmd.Output{Stdout: []byte(names)}, nil
		}
		return cephcmd.Output{Stdout: []byte(`["vm-100-disk-0","gone","stray name"]`)}, nil
	case "info":
		f.mu.Lock()
		gone := f.gone
		f.mu.Unlock()
		if opts["--image"] == gone || opts["--image"] == "gone" {
			return cephcmd.Output{ExitCode: 2, Stderr: []byte("(2) No such file or directory")}, nil
		}
		return cephcmd.Output{Stdout: []byte(`{"name":"vm-100-disk-0","id":"5f2c","size":1073741824,"objects":256,"order":22,"object_size":4194304,"snapshot_count":0,"format":2,"features":["layering","exclusive-lock","object-map","fast-diff"],"op_features":[],"flags":[]}`)}, nil
	case "snap ls --all", "children --all", "trash ls --all --long":
		return cephcmd.Output{Stdout: []byte(`[]`)}, nil
	case "status":
		return cephcmd.Output{Stdout: []byte(`{"watchers":[{"address":"192.0.2.11:0/1234","client":4182,"cookie":1}]}`)}, nil
	case "du":
		return cephcmd.Output{Stdout: []byte(`{"images":[{"name":"vm-100-disk-0","id":"5f2c","provisioned_size":1073741824,"used_size":4096}]}`)}, nil
	}
	return cephcmd.Output{ExitCode: 22, Stderr: []byte("unknown command")}, nil
}

func (f *rbdFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func rbdSession(t *testing.T, run connections.Run, sensitive bool, f *rbdFake) *session {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &session{spec: connections.Spec{Run: run, Sensitive: sensitive}, runner: f, life: ctx, done: make(chan struct{}), changed: make(chan struct{})}
	t.Cleanup(s.storage.closeReaders)
	osd := cluster.Status{State: cluster.StateOK, DataAt: time.Now()}
	s.publish(&cluster.Snapshot{
		FSID: storageFSID, Seq: 1, Release: cluster.ReleaseInfo{Major: 19}, Parts: map[cluster.Part]cluster.Status{cluster.PartOSDMap: osd},
		Pools: []cluster.Pool{{Name: "vms", Applications: []string{"rbd"}}, {Name: "fs", Applications: []string{"cephfs"}}},
	})
	return s
}

func rbdAction(t *testing.T, s *session, action string, input any) (map[string]any, error) {
	t.Helper()
	p := &provider{}
	out, handled, err := p.runStorageAction(context.Background(), s, resource.ActionRequest{Action: action, Input: mustValue(t, input)})
	if !handled {
		t.Fatalf("%s is not handled", action)
	}
	if err != nil {
		return nil, err
	}
	native, err := resource.NativeFromValue(out)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(native)
	if strings.Contains(string(raw), "null") {
		t.Errorf("a null in the answer of %s: %s", action, raw)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m, nil
}

var rbdOn = connections.Run{User: "ro", RBDUser: "rbd-ro"}

func partOf(m map[string]any) (state, reason string) {
	p, _ := m["part"].(map[string]any)
	state, _ = p["state"].(string)
	reason, _ = p["reason"].(string)
	return
}

func TestStorageImagesOffWithoutAnRBDUserRunsNothing(t *testing.T) {
	f := &rbdFake{}
	s := rbdSession(t, connections.Run{User: "ro"}, false, f)
	m, err := rbdAction(t, s, actionStorageImages, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if state, reason := partOf(m); state != "off" || !strings.Contains(reason, "rbd_user") || f.count() != 0 {
		t.Errorf("%s %q %d", state, reason, f.count())
	}
	if _, err := rbdAction(t, s, actionStorageImage, map[string]any{"pool": "vms", "image": "a"}); codeOf(err) != "UNSUPPORTED" || f.count() != 0 {
		t.Errorf("one image while off: %v", err)
	}
}

func TestStorageImagesListsAPageAndTellsWhatItCannotRead(t *testing.T) {
	f := &rbdFake{}
	s := rbdSession(t, rbdOn, false, f)
	if f.count() != 0 {
		t.Fatal("a command ran before a page asked")
	}
	m, err := rbdAction(t, s, actionStorageImages, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	state, reason := partOf(m)
	if state != "partial" || !strings.Contains(reason, "1 image name is not readable") || !strings.Contains(reason, "1 image was deleted") {
		t.Errorf("%s: %s", state, reason)
	}
	images, _ := m["images"].([]any)
	if len(images) != 2 || m["total"] != float64(2) || m["next_cursor"] != "" || m["pending"] != float64(0) {
		t.Fatalf("%v", m)
	}
	first := images[0].(map[string]any)
	if !strings.HasPrefix(first["id"].(string), "unreadable:") && first["id"] != "vms/vm-100-disk-0" {
		t.Errorf("%v", first)
	}
	var disk map[string]any
	for _, im := range images {
		if im.(map[string]any)["name"] == "vm-100-disk-0" {
			disk = im.(map[string]any)
		}
	}
	if disk["looks_like"] != "proxmox-vm-disk" || disk["guest"] != float64(100) || disk["header_read"] != true {
		t.Errorf("%v", disk)
	}
	list, _, _, _ := s.storage.list(typeRBDImage)
	if len(list) != 2 {
		t.Errorf("the store holds %d images", len(list))
	}
	if gone := f.count(); gone == 0 {
		t.Error("nothing was read")
	}
}

func TestStorageImagesStatesAreNotErrors(t *testing.T) {
	for state, tc := range map[string]struct {
		exit   int
		stderr string
	}{
		"denied":      {13, "(13) Permission denied"},
		"missing":     {127, "rbd: command not found"},
		"unsupported": {22, "unrecognised option"},
	} {
		f := &rbdFake{exit: tc.exit, stderr: tc.stderr}
		m, err := rbdAction(t, rbdSession(t, rbdOn, false, f), actionStorageImages, map[string]any{"pool": "vms"})
		if err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if got, reason := partOf(m); got != state || reason == "" || strings.Contains(reason, tc.stderr) {
			t.Errorf("%s: %s %q", state, got, reason)
		}
	}
	m, err := rbdAction(t, rbdSession(t, rbdOn, false, &rbdFake{}), actionStorageImages, map[string]any{"pool": "fs"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := partOf(m); got != "none" {
		t.Errorf("a pool without rbd: %s", got)
	}
}

func TestStorageImagesRefusesWhatIsNotAParameter(t *testing.T) {
	s := rbdSession(t, rbdOn, false, &rbdFake{})
	for _, in := range []map[string]any{{"cursor": 5}, {"limit": 5}, {"namespace": 3}} {
		if _, err := rbdAction(t, s, actionStorageImages, in); codeOf(err) != "INVALID_INPUT" {
			t.Errorf("%v: %v", in, err)
		}
	}
}

func TestStorageImageGivesAddressesOnlyWithSensitive(t *testing.T) {
	for _, sensitive := range []bool{false, true} {
		f := &rbdFake{}
		s := rbdSession(t, rbdOn, sensitive, f)
		m, err := rbdAction(t, s, actionStorageImage, map[string]any{"pool": "vms", "image": "vm-100-disk-0"})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(m)
		if has := strings.Contains(string(raw), "192.0.2.11"); has != sensitive || m["sensitive"] != sensitive {
			t.Errorf("sensitive %v: address in the answer %v: %s", sensitive, has, raw)
		}
		if note, _ := m["looks_like_note"].(string); !strings.Contains(note, "Looks like a disk of Proxmox VE guest 100") || !strings.Contains(note, "guess") {
			t.Errorf("note %q", note)
		}
		image := m["image"].(map[string]any)
		used := image["used"].(map[string]any)
		if used["state"] != "measured" || used["bytes"] != float64(4096) {
			t.Errorf("used %v", used)
		}
		// What the store keeps for the kind holds an address under the same rule.
		list, _, _, _ := s.storage.list(typeRBDImage)
		if len(list) != 1 || strings.Contains(string(list[0].Raw), "192.0.2.11") == !sensitive {
			t.Errorf("store %d %s", len(list), list[0].Raw)
		}
	}
}

func TestStorageImageErrors(t *testing.T) {
	f := &rbdFake{}
	s := rbdSession(t, rbdOn, false, f)
	for name, tc := range map[string]struct {
		in   map[string]any
		code string
	}{
		"missing image":      {map[string]any{"pool": "vms"}, "INVALID_INPUT"},
		"option as image":    {map[string]any{"pool": "vms", "image": "--all"}, "INVALID_INPUT"},
		"bad pool":           {map[string]any{"pool": "a;b", "image": "x"}, "INVALID_INPUT"},
		"bad namespace":      {map[string]any{"pool": "vms", "namespace": "$(id)", "image": "x"}, "INVALID_INPUT"},
		"pool without rbd":   {map[string]any{"pool": "fs", "image": "x"}, "NOT_FOUND"},
		"unknown pool":       {map[string]any{"pool": "nope", "image": "x"}, "NOT_FOUND"},
		"image deleted":      {map[string]any{"pool": "vms", "image": "gone"}, "NOT_FOUND"},
		"unknown parameters": {map[string]any{"pool": "vms", "image": "x", "force": true}, "INVALID_INPUT"},
	} {
		before := f.count()
		if _, err := rbdAction(t, s, actionStorageImage, tc.in); codeOf(err) != tc.code {
			t.Errorf("%s: %v", name, err)
		}
		if tc.code == "INVALID_INPUT" || name != "image deleted" {
			if f.count() != before {
				t.Errorf("%s: a command ran", name)
			}
		}
	}
	for kind, tc := range map[string]struct {
		exit   int
		stderr string
		code   string
	}{
		"denied":  {13, "(13) Permission denied", "FORBIDDEN"},
		"missing": {127, "rbd: command not found", "UNSUPPORTED"},
		"failed":  {1, "rbd: boom", "UNAVAILABLE"},
	} {
		_, err := rbdAction(t, rbdSession(t, rbdOn, false, &rbdFake{exit: tc.exit, stderr: tc.stderr}), actionStorageImage, map[string]any{"pool": "vms", "image": "vm-100-disk-0"})
		var op *resource.ResourceOperationError
		if codeOf(err) != tc.code || !asOp(err, &op) || strings.Contains(op.Message, "boom") {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func asOp(err error, op **resource.ResourceOperationError) bool {
	for err != nil {
		if o, ok := err.(*resource.ResourceOperationError); ok {
			*op = o
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// The reader is closed with the session, and an action after that is refused.
func TestStorageImagesAfterTheSessionClosed(t *testing.T) {
	f := &rbdFake{}
	s := rbdSession(t, rbdOn, false, f)
	if _, err := rbdAction(t, s, actionStorageImages, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	s.storage.closeReaders()
	before := f.count()
	if _, err := rbdAction(t, s, actionStorageImages, map[string]any{}); err == nil || f.count() != before {
		t.Errorf("an action after close: %v %d", err, f.count()-before)
	}
}

func TestRBDActionDescriptors(t *testing.T) {
	ds := rbdActionDescriptors()
	if len(ds) != 2 || ds[0].ID != "storage_images" || ds[1].ID != "storage_image" {
		t.Fatalf("%+v", ds)
	}
	for _, d := range ds {
		if d.Effect != "read" || !d.Idempotent || d.Follows != nil {
			t.Errorf("%s: %+v", d.ID, d)
		}
		if _, ok := d.OutputSchema.Properties["fsid"]; !ok {
			t.Errorf("%s: no fsid in the output", d.ID)
		}
	}
	for _, member := range []string{"part", "images", "pools", "total", "next_cursor", "pending"} {
		if _, ok := ds[0].OutputSchema.Properties[member]; !ok {
			t.Errorf("storage_images: no %s in the output", member)
		}
	}
	for _, member := range []string{"image", "snapshots", "children", "watchers", "used", "looks_like_note", "sensitive"} {
		if _, ok := ds[1].OutputSchema.Properties[member]; !ok {
			t.Errorf("storage_image: no %s in the output", member)
		}
	}
}

func storedIDs(s *session, typ string) []string { return s.storage.ids(typ) }

// An image that is deleted leaves the store, whether its own page or a newer list finds out.
func TestADeletedImageLeavesTheStore(t *testing.T) {
	withClock(t)
	f := &rbdFake{}
	s := rbdSession(t, rbdOn, false, f)
	open := func() error {
		_, err := rbdAction(t, s, actionStorageImage, map[string]any{"pool": "vms", "image": "vm-100-disk-0"})
		return err
	}
	if err := open(); err != nil {
		t.Fatal(err)
	}
	if got := storedIDs(s, typeRBDImage); len(got) != 1 || got[0] != "vms/vm-100-disk-0" {
		t.Fatalf("stored %v", got)
	}
	// Its own page, once the header is read again, finds it gone.
	f.mu.Lock()
	f.gone = "vm-100-disk-0"
	f.mu.Unlock()
	_ = storageClock.wait(context.Background(), 2*time.Minute)
	if err := open(); codeOf(err) != "NOT_FOUND" {
		t.Fatalf("%v", err)
	}
	if got := storedIDs(s, typeRBDImage); len(got) != 0 {
		t.Fatalf("a deleted image stays: %v", got)
	}

	// A list read after the image's header that no longer names it.
	f.mu.Lock()
	f.gone = ""
	f.mu.Unlock()
	_ = storageClock.wait(context.Background(), 2*time.Minute)
	if err := open(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.names = `["other"]`
	f.mu.Unlock()
	_ = storageClock.wait(context.Background(), 2*time.Minute)
	m, err := rbdAction(t, s, actionStorageImages, map[string]any{"pool": "vms"})
	if err != nil {
		t.Fatal(err)
	}
	for _, img := range m["images"].([]any) {
		if img.(map[string]any)["name"] == "vm-100-disk-0" {
			t.Error("the list shows a deleted image")
		}
	}
	if got := storedIDs(s, typeRBDImage); slices.Contains(got, "vms/vm-100-disk-0") {
		t.Fatalf("a deleted image stays: %v", got)
	}
}

// An image opened while another storage command holds the lane says so, not that the minute's commands are used up.
func TestAnOpenedImageBehindABusyLaneSaysSo(t *testing.T) {
	err := rbdFailure(cephcmd.ImageRef{PoolRef: cephcmd.PoolRef{Pool: "vms"}, Image: "a"}, &cephcmd.Error{Command: cephcmd.CmdRBDInfo, Kind: cephcmd.KindUnavailable, Detail: rbdread.PaceBusy})
	var op *resource.ResourceOperationError
	if !errors.As(err, &op) || !strings.Contains(op.Message, "still running") || strings.Contains(op.Message, "30") {
		t.Errorf("%v", err)
	}
}

// The host takes a page of the storage kinds only in the form of the SDK: with records and without, with the part off
// and on. A page it refuses (an unknown count kind) leaves the kinds out of search, links and problems.
func TestStoragePagesHaveTheFormOfTheSDK(t *testing.T) {
	f := &rbdFake{}
	for _, s := range []*session{rbdSession(t, rbdOn, false, f), rbdSession(t, connections.Run{User: "ro"}, false, f)} {
		for _, typ := range []string{typeRBDImage, typeS3Bucket, typeS3User} {
			k := kindOf(t, typ)
			page, err := k.storageEnumerate(context.Background(), s, resource.EnumerateRequest{Target: target("lab", typ, nil)})
			if err != nil {
				t.Fatal(err)
			}
			if err := resource.ValidateSourcePage(page); err != nil {
				t.Errorf("%s, empty store: %v", typ, err)
			}
		}
	}
	s := rbdSession(t, rbdOn, false, f)
	if _, err := rbdAction(t, s, actionStorageImages, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	page, err := kindOf(t, typeRBDImage).storageEnumerate(context.Background(), s, resource.EnumerateRequest{Target: target("lab", typeRBDImage, nil)})
	if err != nil || len(page.Records) == 0 {
		t.Fatalf("%d records, %v", len(page.Records), err)
	}
	if err := resource.ValidateSourcePage(page); err != nil {
		t.Errorf("with records: %v", err)
	}
}

// An explicit "Read again" reads anew what is older than a few seconds; the automatic asks keep the cache.
func TestReadAgainSkipsTheCache(t *testing.T) {
	withClock(t)
	f := &rbdFake{}
	s := rbdSession(t, rbdOn, false, f)
	ls := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		n := 0
		for _, c := range f.calls {
			if strings.HasPrefix(c, "ls ") {
				n++
			}
		}
		return n
	}
	if _, err := rbdAction(t, s, actionStorageImages, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	first := ls()
	if _, err := rbdAction(t, s, actionStorageImages, map[string]any{}); err != nil || ls() != first {
		t.Fatalf("an automatic ask read again: %d then %d, %v", first, ls(), err)
	}
	_ = storageClock.wait(context.Background(), 10*time.Second)
	if _, err := rbdAction(t, s, actionStorageImages, map[string]any{"again": 1}); err != nil || ls() == first {
		t.Fatalf("Read again kept the minute-old list: %d then %d, %v", first, ls(), err)
	}
	if _, err := rbdAction(t, s, actionStorageImages, map[string]any{"again": -1}); err == nil {
		t.Error("a negative again was taken")
	}
}

// A page that asks again until nothing is left to read tells an answer that brought nothing from none by the host's generation, and the host shows no
// answer that equals the one before. Two runs of an action therefore never answer equal, also when nothing was read, the cache served the lists and the clock stood.
func TestTwoRunsOfAnActionNeverAnswerEqual(t *testing.T) {
	withClock(t)
	f := &rbdFake{}
	s := rbdSession(t, rbdOn, false, f)
	var seen []string
	for range 3 {
		out, err := rbdAction(t, s, actionStorageImages, map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := out["answered_at"].(float64)
		if raw == 0 {
			t.Fatalf("no answered_at: %v", out)
		}
		seen = append(seen, fmt.Sprint(raw))
	}
	if seen[0] == seen[1] || seen[1] == seen[2] || seen[0] == seen[2] {
		t.Errorf("equal stamps %v", seen)
	}
}
