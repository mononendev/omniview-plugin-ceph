package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// storageAnswers is the file of the answers that the pages of the explorer are tested with: one answer of a read
// action for each state that a page draws, made here by the actions themselves, so that the backend and the pages
// cannot drift apart. `go test ./pkg/plugin -run TestStorageAnswersForThePages -update` writes it.
const storageAnswers = "../../ui/src/pages/storage/answers.golden.json"

// recorded is one answer: the action, its input, and what it answered or the code of its failure.
type recorded struct {
	Action string         `json:"action"`
	Input  map[string]any `json:"input"`
	Answer any            `json:"answer,omitempty"`
	Code   string         `json:"code,omitempty"`
}

func record(t *testing.T, s *session, action string, input map[string]any) recorded {
	t.Helper()
	p := &provider{}
	// The stamp of an answer is the time of its run: fixed here, so that the golden answers do not move.
	stampClock = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	lastStamp.Store(0)
	out, handled, err := p.runStorageAction(context.Background(), s, resource.ActionRequest{Action: action, Input: mustValue(t, input)})
	stampClock = nil
	if !handled {
		t.Fatalf("%s is not handled", action)
	}
	r := recorded{Action: action, Input: input}
	if err != nil {
		r.Code = codeOf(err)
		if r.Code == "" {
			t.Fatalf("%s: %v", action, err)
		}
		return r
	}
	native, err := resource.NativeFromValue(out)
	if err != nil {
		t.Fatal(err)
	}
	r.Answer = native
	return r
}

// rbdSnapshotSession is a session with an rbd user whose snapshot has the given pools, and the OSD map only when osd.
func rbdSnapshotSession(t *testing.T, f *rbdFake, osd bool, pools ...cluster.Pool) *session {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &session{spec: connections.Spec{Run: rbdOn}, runner: f, life: ctx, done: make(chan struct{}), changed: make(chan struct{})}
	t.Cleanup(s.storage.closeReaders)
	parts := map[cluster.Part]cluster.Status{}
	if osd {
		parts[cluster.PartOSDMap] = cluster.Status{State: cluster.StateOK, DataAt: time.Now()}
	}
	s.publish(&cluster.Snapshot{FSID: storageFSID, Seq: 1, Release: cluster.ReleaseInfo{Major: 19}, Parts: parts, Pools: pools})
	return s
}

func storageAnswersNow(t *testing.T) map[string]recorded {
	withClock(t)
	out := map[string]recorded{}
	vms := cluster.Pool{Name: "vms", Applications: []string{"rbd"}}
	all := map[string]any{}
	one := map[string]any{"pool": "vms", "image": "vm-100-disk-0"}

	// Block images.
	out["images.off"] = record(t, rbdSession(t, connections.Run{User: "ro"}, false, &rbdFake{}), actionStorageImages, all)
	out["images.reading"] = record(t, rbdSnapshotSession(t, &rbdFake{}, false, vms), actionStorageImages, all)
	out["images.none"] = record(t, rbdSnapshotSession(t, &rbdFake{}, true, cluster.Pool{Name: "fs", Applications: []string{"cephfs"}}), actionStorageImages, all)
	out["images.partial"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{}), actionStorageImages, all)
	out["images.denied"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{exit: 13, stderr: "(13) Permission denied"}), actionStorageImages, map[string]any{"pool": "vms"})
	out["images.missing"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{exit: 127, stderr: "rbd: command not found"}), actionStorageImages, map[string]any{"pool": "vms"})
	var names []string
	for i := range 30 {
		names = append(names, fmt.Sprintf("vm-%d-disk-0", 100+i))
	}
	many, _ := json.Marshal(names)
	out["images.pending"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{names: string(many)}), actionStorageImages, map[string]any{"pool": "vms"})
	out["images.next-page"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{names: string(many)}), actionStorageImages, map[string]any{"pool": "vms", "search": "disk", "cursor": "vms/vm-127-disk-0"})

	// One block image.
	out["image.opened"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{}), actionStorageImage, one)
	out["image.sensitive"] = record(t, rbdSession(t, rbdOn, true, &rbdFake{}), actionStorageImage, one)
	out["image.parts-denied"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{denied: map[string]bool{"status": true, "du": true}}), actionStorageImage, one)
	out["image.not-found"] = record(t, rbdSession(t, rbdOn, false, &rbdFake{gone: "vm-100-disk-0"}), actionStorageImage, one)
	out["image.off"] = record(t, rbdSession(t, connections.Run{User: "ro"}, false, &rbdFake{}), actionStorageImage, one)

	// S3 buckets: Public in each of its forms, a reshard in progress, an indexless bucket.
	gateway := []string{".rgw.root", "default.rgw.meta"}
	kinds := map[string]string{
		"policy --bucket alpha": "policy.public", "policy --bucket versioned": "policy.auth",
		"metadata get bucket.instance:huge:": "instance.public", "metadata get bucket.instance:locked:": "instance.condition",
	}
	run := &rgwRunner{fixture: kinds}
	s := rgwSession(run, "ro-rgw", gateway...)
	out["buckets.pending"] = record(t, s, actionStorageBuckets, all)
	for range 3 {
		record(t, s, actionStorageBuckets, all)
	}
	out["buckets.read"] = record(t, s, actionStorageBuckets, all)
	var lots []string
	for i := range bucketPage + 1 {
		lots = append(lots, fmt.Sprintf("b%03d", i))
	}
	out["buckets.paged"] = record(t, rgwSession(&rgwRunner{names: lots}, "ro-rgw", gateway...), actionStorageBuckets, all)
	out["buckets.search"] = record(t, s, actionStorageBuckets, map[string]any{"search": "acme"})
	for _, b := range []struct{ name, tenant, bucket string }{
		{"bucket.private", "acme", "photos"}, {"bucket.public-acl", "", "alpha"}, {"bucket.public-policy", "", "huge"},
		{"bucket.authenticated", "", "versioned"}, {"bucket.public-unknown", "", "locked"},
		{"bucket.indexless", "", "indexless"}, {"bucket.resharding", "", "resharding"}, {"bucket.quota", "", "quota"},
	} {
		in := map[string]any{"bucket": b.bucket}
		if b.tenant != "" {
			in["tenant"] = b.tenant
		}
		out[b.name] = record(t, s, actionStorageBucket, in)
	}
	notFound := map[string]cephcmd.Output{"bucket stats --bucket gone": {ExitCode: 2, Stderr: []byte("(2) No such file or directory")}}
	out["bucket.not-found"] = record(t, rgwSession(&rgwRunner{answer: notFound}, "ro-rgw", gateway...), actionStorageBucket, map[string]any{"bucket": "gone"})
	deniedStats := map[string]cephcmd.Output{"bucket stats --bucket alpha": {ExitCode: 1, Stderr: []byte("(13) Permission denied")}}
	out["bucket.denied"] = record(t, rgwSession(&rgwRunner{answer: deniedStats}, "ro-rgw", gateway...), actionStorageBucket, map[string]any{"bucket": "alpha"})
	out["bucket.off"] = record(t, rgwSession(&rgwRunner{}, "", gateway...), actionStorageBucket, map[string]any{"bucket": "alpha"})
	out["bucket.no-gateway"] = record(t, rgwSession(&rgwRunner{}, "ro-rgw", "rbd"), actionStorageBucket, map[string]any{"bucket": "alpha"})
	out["buckets.off"] = record(t, rgwSession(&rgwRunner{}, "", gateway...), actionStorageBuckets, all)
	out["buckets.no-gateway"] = record(t, rgwSession(&rgwRunner{}, "ro-rgw", "rbd"), actionStorageBuckets, all)
	deniedList := map[string]cephcmd.Output{"bucket list": {ExitCode: 1, Stderr: []byte("(13) Permission denied")}}
	out["buckets.denied"] = record(t, rgwSession(&rgwRunner{answer: deniedList}, "ro-rgw", gateway...), actionStorageBuckets, all)
	missing := map[string]cephcmd.Output{}
	for _, w := range []string{"realm list", "zonegroup list", "zone list", "bucket list", "reshard list"} {
		missing[w] = cephcmd.Output{ExitCode: 127, Stderr: []byte("radosgw-admin: command not found")}
	}
	out["buckets.missing"] = record(t, rgwSession(&rgwRunner{answer: missing}, "ro-rgw", gateway...), actionStorageBuckets, all)
	empty := map[string]cephcmd.Output{"bucket list": {Stdout: []byte("[]")}}
	out["buckets.empty"] = record(t, rgwSession(&rgwRunner{answer: empty}, "ro-rgw", gateway...), actionStorageBuckets, all)

	// S3 users.
	out["users.read"] = record(t, rgwSession(&rgwRunner{}, "ro-rgw", gateway...), actionStorageUsers, all)
	users := map[string]cephcmd.Output{"user list": {Stdout: []byte(`["alice","acme$bob","carol","dave","erin","acme$frank"]`)}}
	out["users.pending"] = record(t, rgwSession(&rgwRunner{answer: users}, "ro-rgw", gateway...), actionStorageUsers, all)
	deniedUsers := map[string]cephcmd.Output{"user list": {ExitCode: 1, Stderr: []byte("(13) Permission denied")}}
	out["users.denied"] = record(t, rgwSession(&rgwRunner{answer: deniedUsers}, "ro-rgw", gateway...), actionStorageUsers, all)
	out["users.off"] = record(t, rgwSession(&rgwRunner{}, "", gateway...), actionStorageUsers, all)
	// The real output of Ceph 19.2.9: sbx-alice owns 12 buckets, one of them without an index, which bucket limit
	// check leaves out; the stats of that one name its owner.
	real19 := func() *session {
		s := rgwSession(&rgwRunner{real: "../cephcmd/testdata/real/19.2.9/rgw", binary: "19.2.9"}, "ro-rgw", gateway...)
		s.latest.Release.Major = 19
		return s
	}
	r19 := real19()
	out["users.real-19.2.9"] = record(t, r19, actionStorageUsers, all)
	aliceSearch := map[string]any{"search": "sbx-alice"}
	for range 6 {
		record(t, r19, actionStorageBuckets, aliceSearch)
	}
	out["buckets.real-19.2.9-alice"] = record(t, r19, actionStorageBuckets, aliceSearch)
	out["users.no-gateway"] = record(t, rgwSession(&rgwRunner{}, "ro-rgw", "rbd"), actionStorageUsers, all)
	return out
}

// The pages of the explorer are tested with answers that the actions made: a change of a shape or a state here
// changes the file the pages read, and their tests see it.
func TestStorageAnswersForThePages(t *testing.T) {
	answers := storageAnswersNow(t)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(answers); err != nil {
		t.Fatal(err)
	}
	for name, r := range answers {
		if r.Answer == nil && r.Code == "" {
			t.Errorf("%s has no answer", name)
		}
	}
	path := filepath.FromSlash(storageAnswers)
	if *update {
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	held, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(held, buf.Bytes()) {
		t.Errorf("%s differs from what the actions answer now: run go test ./pkg/plugin -run TestStorageAnswersForThePages -update, then the tests of the pages", storageAnswers)
	}
}
