package plugin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

const (
	rgwFakeAccess = "AKIAFAKEFAKE0000042Z"
	rgwFakeSecret = "c2VjcmV0L2Zha2Uvc2VjcmV0K2tleS9mb3IvdGVzdHM"
	rgwFixtures   = "../cephcmd/testdata/rgw/tentacle"
)

// testClock makes the pacing of the reader instant: a sleep moves the clock.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return nil
}

func withClock(t *testing.T) {
	c := &testClock{t: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)}
	storageClock.now, storageClock.wait = c.now, c.sleep
	t.Cleanup(func() { storageClock.now, storageClock.wait = nil, nil })
}

// rgwRunner serves the fixtures of testdata/rgw by the words of the command, and notes them.
type rgwRunner struct {
	mu     sync.Mutex
	calls  []string
	answer map[string]cephcmd.Output
	names  []string
	// fixture names the fixture of the commands that begin with a key, before the usual one.
	fixture map[string]string
	// binary is the version `radosgw-admin --version` prints, 20.2.5 when empty.
	binary string
	// real, when set, is a directory of real output (testdata/real/<version>/rgw), named by bucket and user.
	real string
}

func (r *rgwRunner) version() string {
	if r.binary == "" {
		return "20.2.5"
	}
	return r.binary
}

func (r *rgwRunner) Close() error { return nil }

func (r *rgwRunner) Run(_ context.Context, v cephcmd.Vector, _ cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	// The head: the program, then its option pairs (time bounds and the options of the release).
	i := 1
	for i+1 < len(argv) && strings.HasPrefix(argv[i], "--") && argv[i] != "--version" {
		i += 2
	}
	w := strings.Join(argv[i:len(argv)-2], " ")
	r.mu.Lock()
	r.calls = append(r.calls, w)
	r.mu.Unlock()
	if out, ok := r.answer[w]; ok {
		return out, nil
	}
	if w == "--version" {
		return cephcmd.Output{Stdout: []byte("ceph version " + r.version() + " (0000000000000000000000000000000000000000) tentacle (stable)\n")}, nil
	}
	if w == "bucket list" && r.names != nil {
		b, _ := json.Marshal(r.names)
		return cephcmd.Output{Stdout: b}, nil
	}
	if r.real != "" {
		return r.realOutput(w)
	}
	name := strings.ReplaceAll(w, " ", "_")
	switch {
	case strings.HasPrefix(w, "bucket stats --bucket "):
		name = "bucket_stats." + strings.ReplaceAll(strings.TrimPrefix(w, "bucket stats --bucket "), "/", "_")
		if r.names != nil {
			name = "bucket_stats.alpha"
		}
	case strings.HasPrefix(w, "policy "):
		name = "policy.private"
	case strings.HasPrefix(w, "metadata get "):
		name = "instance.none"
	case strings.HasPrefix(w, "user stats "):
		name = "user_stats"
	}
	for prefix, file := range r.fixture {
		if strings.HasPrefix(w, prefix) {
			name = file
		}
	}
	b, err := os.ReadFile(filepath.Join(rgwFixtures, name+".json"))
	if err != nil {
		return cephcmd.Output{ExitCode: 2, Stderr: []byte("(2) No such file or directory")}, nil
	}
	s := strings.NewReplacer("@ACCESS@", rgwFakeAccess, "@SECRET@", rgwFakeSecret, "@SECRET_B64@", base64.StdEncoding.EncodeToString([]byte(rgwFakeSecret))).Replace(string(b))
	return cephcmd.Output{Stdout: []byte(s)}, nil
}

// realOutput serves the real output of a release, named as the harness wrote it.
func (r *rgwRunner) realOutput(w string) (cephcmd.Output, error) {
	flat := func(s string) string { return strings.NewReplacer("/", "_", "$", "_").Replace(s) }
	name := strings.ReplaceAll(w, " ", "_")
	switch {
	case strings.HasPrefix(w, "bucket stats --bucket "):
		name = "bucket_stats." + flat(strings.TrimPrefix(w, "bucket stats --bucket "))
	case strings.HasPrefix(w, "policy --bucket "):
		name = "policy." + flat(strings.TrimPrefix(w, "policy --bucket "))
	case strings.HasPrefix(w, "metadata get bucket.instance:"):
		key := strings.TrimPrefix(w, "metadata get bucket.instance:")
		name = "instance." + flat(key[:strings.LastIndex(key, ":")])
	case strings.HasPrefix(w, "user stats --uid "):
		f := strings.Fields(strings.TrimPrefix(w, "user stats --uid "))
		name = "user_stats." + f[0]
		if len(f) == 3 {
			name = "user_stats." + f[2] + "_" + f[0]
		}
	}
	b, err := os.ReadFile(filepath.Join(r.real, name+".json"))
	if err != nil {
		return cephcmd.Output{ExitCode: 2, Stderr: []byte("(2) No such file or directory")}, nil
	}
	return cephcmd.Output{Stdout: b}, nil
}

func (r *rgwRunner) count(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func rgwSession(run *rgwRunner, rgwUser string, pools ...string) *session {
	var ps []cluster.Pool
	for _, p := range pools {
		pool := cluster.Pool{Name: p}
		if strings.Contains(p, "rgw") {
			pool.Applications = []string{"rgw"}
		}
		ps = append(ps, pool)
	}
	return &session{
		spec:   connections.Spec{Run: connections.Run{User: "ro", RGWUser: rgwUser}},
		runner: run,
		latest: &cluster.Snapshot{FSID: storageFSID, Seq: 1, Release: cluster.ReleaseInfo{Major: 20}, Pools: ps},
	}
}

func rgwCall(t *testing.T, s *session, action, input string, out any) error {
	t.Helper()
	in := resource.Value{}
	if input != "" {
		var err error
		if in, err = resource.JSONToValue([]byte(input)); err != nil {
			t.Fatal(err)
		}
	}
	v, handled, err := (&provider{}).runRGWAction(context.Background(), s, resource.ActionRequest{Action: action, Input: in})
	if !handled {
		t.Fatalf("%s not handled", action)
	}
	if err != nil {
		return err
	}
	native, err := resource.NativeFromValue(v)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(native)
	for _, secret := range []string{rgwFakeAccess, rgwFakeSecret} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("a key is in the answer of %s: %.200s", action, raw)
		}
	}
	if strings.Contains(string(raw), ":null") {
		t.Errorf("an answer holds a null: %.400s", raw)
	}
	return json.Unmarshal(raw, out)
}

func TestRGWActionsAreOnlyThoseOfTheGateway(t *testing.T) {
	_, handled, err := (&provider{}).runRGWAction(context.Background(), &session{}, resource.ActionRequest{Action: "survival"})
	if handled || err != nil {
		t.Errorf("%v %v", handled, err)
	}
	ids := map[string]bool{}
	for _, d := range rgwActionDescriptors() {
		ids[d.ID] = true
		if d.Effect != "read" && string(d.Effect) != "read" {
			t.Logf("effect %v", d.Effect)
		}
	}
	for _, id := range []string{actionStorageBuckets, actionStorageBucket, actionStorageUsers} {
		if !ids[id] {
			t.Errorf("no descriptor for %s", id)
		}
	}
}

func TestRGWPartsOffAndNoGateway(t *testing.T) {
	run := &rgwRunner{}
	var bo bucketsOutput
	s := rgwSession(run, "", ".rgw.root")
	if err := rgwCall(t, s, actionStorageBuckets, "", &bo); err != nil || bo.Part.State != storage.StateOff || !strings.Contains(bo.Part.Reason, "rgw_user") || bo.Buckets == nil {
		t.Fatalf("%+v %v", bo.Part, err)
	}
	var bk bucketOutput
	if err := rgwCall(t, s, actionStorageBucket, `{"bucket":"alpha"}`, &bk); err != nil || bk.Part.State != storage.StateOff || bk.Bucket != nil {
		t.Errorf("%+v %v", bk, err)
	}
	var uo usersOutput
	if err := rgwCall(t, s, actionStorageUsers, "", &uo); err != nil || uo.Part.State != storage.StateOff || uo.Users == nil {
		t.Errorf("%+v %v", uo.Part, err)
	}
	// On, but no pool of a gateway: its own state, and no command (radosgw-admin would try to make a zone).
	s = rgwSession(run, "ro-rgw", "rbd")
	for action, out := range map[string]any{actionStorageBuckets: &bo, actionStorageBucket: &bk, actionStorageUsers: &uo} {
		in := ""
		if action == actionStorageBucket {
			in = `{"bucket":"alpha"}`
		}
		if err := rgwCall(t, s, action, in, out); err != nil {
			t.Fatal(err)
		}
	}
	if bo.Part.State != storage.StateNone || bk.Part.State != storage.StateNone || uo.Part.State != storage.StateNone || len(run.calls) != 0 {
		t.Errorf("%v %v %v %v", bo.Part, bk.Part, uo.Part, run.calls)
	}
}

func TestRGWBucketsAreReadAFewAtATime(t *testing.T) {
	withClock(t)
	run := &rgwRunner{}
	s := rgwSession(run, "ro-rgw", ".rgw.root", "default.rgw.meta")
	var out bucketsOutput
	if err := rgwCall(t, s, actionStorageBuckets, "", &out); err != nil {
		t.Fatal(err)
	}
	if !out.Gateway.Present || out.Gateway.Zone != "default" || out.Total != 10 || len(out.Buckets) != 10 || out.Part.State != storage.StatePartial {
		t.Fatalf("%+v %d", out.Part, out.Total)
	}
	// 9 buckets are readable, 4 read in a round: 5 are pending.
	if out.Pending != 5 || run.count("bucket stats") != 4 {
		t.Errorf("pending %d, stats read %d", out.Pending, run.count("bucket stats"))
	}
	for i := 0; i < 3; i++ {
		if err := rgwCall(t, s, actionStorageBuckets, "", &out); err != nil {
			t.Fatal(err)
		}
	}
	if out.Pending != 0 {
		t.Errorf("pending %d after the rounds", out.Pending)
	}
	// What was read is what the kind serves.
	entries, part, _, _ := s.storage.list(typeS3Bucket)
	if len(entries) != 10 || part.State == storage.StateNotRead {
		t.Errorf("%d %+v", len(entries), part)
	}
	// Search narrows by name, tenant and owner.
	if err := rgwCall(t, s, actionStorageBuckets, `{"search":"ACME"}`, &out); err != nil || out.Total != 1 || out.Buckets[0].ID != "acme/photos" {
		t.Errorf("%+v %v", out.Buckets, err)
	}
	if err := rgwCall(t, s, actionStorageBuckets, `{"search":"bob"}`, &out); err != nil || out.Total != 1 {
		t.Errorf("by owner: %d %v", out.Total, err)
	}
	if err := rgwCall(t, s, actionStorageBuckets, `{"search":"nothing"}`, &out); err != nil || out.Total != 0 || out.Buckets == nil {
		t.Errorf("%+v %v", out, err)
	}
	if err := rgwCall(t, s, actionStorageBuckets, `{"cursor":1}`, &out); err == nil {
		t.Error("a cursor that is not text was accepted")
	}
	if err := rgwCall(t, s, actionStorageBuckets, `{"limit":5}`, &out); err == nil {
		t.Error("an unknown parameter was accepted")
	}
}

func TestRGWBucketsPageWithACursor(t *testing.T) {
	withClock(t)
	run := &rgwRunner{}
	for i := range 450 {
		run.names = append(run.names, fmt.Sprintf("b%04d", i))
	}
	s := rgwSession(run, "ro-rgw", ".rgw.root")
	var out bucketsOutput
	var seen []string
	cursor := ""
	for page := 0; page < 4; page++ {
		in := ""
		if cursor != "" {
			in = fmt.Sprintf(`{"cursor":%q}`, cursor)
		}
		if err := rgwCall(t, s, actionStorageBuckets, in, &out); err != nil {
			t.Fatal(err)
		}
		if out.Total != 450 {
			t.Fatalf("total %d", out.Total)
		}
		for _, b := range out.Buckets {
			seen = append(seen, string(b.ID))
		}
		if out.NextCursor == "" {
			break
		}
		cursor = out.NextCursor
	}
	if len(seen) != 450 || seen[0] != "b0000" || seen[449] != "b0449" || out.NextCursor != "" {
		t.Errorf("%d pages' worth: %d, last %q", 3, len(seen), out.NextCursor)
	}
}

func TestRGWOneBucket(t *testing.T) {
	withClock(t)
	run := &rgwRunner{}
	s := rgwSession(run, "ro-rgw", ".rgw.root")
	var out bucketOutput
	if err := rgwCall(t, s, actionStorageBucket, `{"tenant":"acme","bucket":"photos"}`, &out); err != nil {
		t.Fatal(err)
	}
	if out.Bucket == nil || out.Bucket.ID != "acme/photos" || out.Bucket.Owner != "acme$bob" || out.Part.State != storage.StateOK || out.Bucket.Public != "no" || out.PublicWhy == "" {
		t.Errorf("%+v", out)
	}
	if entries, _, _, _ := s.storage.list(typeS3Bucket); len(entries) != 1 || entries[0].ID != "acme/photos" {
		t.Errorf("%+v", entries)
	}
	for _, in := range []string{`{}`, `{"bucket":""}`, `{"bucket":"a b"}`, `{"bucket":"x","tenant":"a/b"}`, `{"bucket":"x","extra":1}`, `{"bucket":"--all"}`} {
		if err := rgwCall(t, s, actionStorageBucket, in, &out); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
	// A bucket that does not exist is not found; a refusal is a state of the part.
	run.answer = map[string]cephcmd.Output{"bucket stats --bucket gone": {ExitCode: 2, Stderr: []byte("(2) No such file or directory")}}
	err := rgwCall(t, s, actionStorageBucket, `{"bucket":"gone"}`, &out)
	if e, ok := err.(*resource.ResourceOperationError); !ok || e.Code != "NOT_FOUND" {
		t.Errorf("%v", err)
	}
	run.answer["bucket stats --bucket nope"] = cephcmd.Output{ExitCode: 1, Stderr: []byte("(13) Permission denied access_key=" + rgwFakeAccess)}
	out = bucketOutput{}
	if err := rgwCall(t, s, actionStorageBucket, `{"bucket":"nope"}`, &out); err != nil || out.Part.State != storage.StateDenied || out.Bucket != nil {
		t.Errorf("%+v %v", out, err)
	}
	if strings.Contains(out.Part.Reason, rgwFakeAccess) {
		t.Error("a key is in the reason")
	}
}

func TestRGWUsers(t *testing.T) {
	withClock(t)
	run := &rgwRunner{}
	s := rgwSession(run, "ro-rgw", ".rgw.root")
	var out usersOutput
	if err := rgwCall(t, s, actionStorageUsers, "", &out); err != nil {
		t.Fatal(err)
	}
	if out.Part.State != storage.StateOK || out.Total != 3 || out.Pending != 0 {
		t.Fatalf("%+v pending %d", out.Part, out.Pending)
	}
	for _, u := range out.Users {
		if u.ID != "carol" && (!u.StatsRead || u.Bytes != 5120) {
			t.Errorf("%+v", u)
		}
	}
	if entries, _, _, _ := s.storage.list(typeS3User); len(entries) != 3 || entries[0].ID != "acme$bob" {
		t.Errorf("%+v", entries)
	}
	// The right to read the user records is missing: denied, with the namespace, and no list.
	run = &rgwRunner{answer: map[string]cephcmd.Output{"user list": {ExitCode: 1, Stderr: []byte("(13) Permission denied")}}}
	s = rgwSession(run, "ro-rgw", ".rgw.root")
	if err := rgwCall(t, s, actionStorageUsers, "", &out); err != nil || out.Part.State != storage.StateDenied || !strings.Contains(out.Part.Reason, "users.uid") || len(out.Users) != 0 {
		t.Errorf("%+v %v", out.Part, err)
	}
	if err := rgwCall(t, s, actionStorageUsers, `{"x":1}`, &out); err == nil {
		t.Error("a parameter was accepted")
	}
}

// The reader lives in the store, one for the session, and is closed with it.
func TestRGWReaderIsOnePerSession(t *testing.T) {
	run := &rgwRunner{}
	s := rgwSession(run, "ro-rgw", ".rgw.root")
	snap, _ := s.newest()
	a, err := rgwReader(s, snap)
	b, _ := rgwReader(s, snap)
	if err != nil || a != b {
		t.Fatal("two readers for one session")
	}
	s.storage.closeReaders()
	if _, err := rgwReader(s, snap); err == nil {
		t.Error("a reader after the session closed")
	}
}

// A bucket that its own page finds deleted leaves the store and the list, before the list is read again.
func TestADeletedBucketLeavesTheStoreAndTheList(t *testing.T) {
	withClock(t)
	run := &rgwRunner{names: []string{"alpha", "beta"}}
	s := rgwSession(run, "ro-rgw", ".rgw.root", "default.rgw.meta")
	var out bucketsOutput
	for range 2 {
		if err := rgwCall(t, s, actionStorageBuckets, "", &out); err != nil {
			t.Fatal(err)
		}
	}
	if out.Total != 2 || len(storedIDs(s, typeS3Bucket)) != 2 {
		t.Fatalf("%d %v", out.Total, storedIDs(s, typeS3Bucket))
	}
	_ = storageClock.wait(context.Background(), 2*time.Minute)
	run.mu.Lock()
	run.answer = map[string]cephcmd.Output{"bucket stats --bucket beta": {ExitCode: 2, Stderr: []byte("(2) No such file or directory")}}
	run.mu.Unlock()
	var one bucketOutput
	if err := rgwCall(t, s, actionStorageBucket, `{"bucket":"beta"}`, &one); codeOf(err) != "NOT_FOUND" {
		t.Fatalf("%v", err)
	}
	if got := storedIDs(s, typeS3Bucket); slices.Contains(got, "beta") {
		t.Errorf("the store keeps a deleted bucket: %v", got)
	}
	if err := rgwCall(t, s, actionStorageBuckets, "", &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 1 || out.Buckets[0].ID != "alpha" || slices.Contains(storedIDs(s, typeS3Bucket), "beta") {
		t.Errorf("the list keeps a deleted bucket: %+v", out.Buckets)
	}
}

// radosgw-admin runs only on a release whose start options were measured; a newer or unknown one runs nothing.
func TestRGWRunsOnlyOnAMeasuredRelease(t *testing.T) {
	withClock(t)
	for _, major := range []int{0, 17, 18, 21} {
		run := &rgwRunner{}
		s := rgwSession(run, "ro-rgw", ".rgw.root", "default.rgw.meta")
		s.latest.Release.Major = major
		var out bucketsOutput
		if err := rgwCall(t, s, actionStorageBuckets, "", &out); err != nil || out.Part.State != storage.StateUnsupported || len(run.calls) != 0 {
			t.Errorf("release %d: %+v %v %v", major, out.Part, err, run.calls)
		}
		var one bucketOutput
		if err := rgwCall(t, s, actionStorageBucket, `{"bucket":"alpha"}`, &one); err != nil || one.Part.State != storage.StateUnsupported {
			t.Errorf("release %d: %+v %v", major, one.Part, err)
		}
		var users usersOutput
		if err := rgwCall(t, s, actionStorageUsers, "", &users); err != nil || users.Part.State != storage.StateUnsupported || len(run.calls) != 0 {
			t.Errorf("release %d: %+v %v", major, users.Part, err)
		}
	}
	// An upgrade in progress: no command until every daemon runs one release.
	run := &rgwRunner{}
	s := rgwSession(run, "ro-rgw", ".rgw.root", "default.rgw.meta")
	s.latest.Release.Mixed = true
	var out bucketsOutput
	if err := rgwCall(t, s, actionStorageBuckets, "", &out); err != nil || out.Part.State != storage.StateUnsupported || !strings.Contains(out.Part.Reason, "upgrade") || len(run.calls) != 0 {
		t.Errorf("mixed: %+v %v %v", out.Part, err, run.calls)
	}
}

// A search by owner on a fresh session cannot know the owners of buckets whose stats are not read: the answer says how
// many, reads them in rounds, and finds the bucket once its owner is known. It never says "none" while owners are
// unknown.
func TestABucketSearchByOwnerWaitsForTheOwners(t *testing.T) {
	withClock(t)
	run := &rgwRunner{}
	s := rgwSession(run, "ro-rgw", ".rgw.root", "default.rgw.meta")
	var out bucketsOutput
	if err := rgwCall(t, s, actionStorageBuckets, `{"search":"bob"}`, &out); err != nil {
		t.Fatal(err)
	}
	if out.Total == 0 && (out.OwnersUnknown == 0 || out.Pending == 0) {
		t.Fatalf("nothing found and nothing pending: %+v", out)
	}
	for i := 0; i < 5 && out.Pending > 0; i++ {
		if err := rgwCall(t, s, actionStorageBuckets, `{"search":"bob"}`, &out); err != nil {
			t.Fatal(err)
		}
	}
	if out.Total != 1 || out.Buckets[0].Owner != "acme$bob" || out.Pending != 0 {
		t.Errorf("%+v", out)
	}
}

// The buckets of a user come from `bucket limit check`, which names them, not from a search of the bucket list.
func TestAUserKnowsItsBuckets(t *testing.T) {
	withClock(t)
	run := &rgwRunner{}
	s := rgwSession(run, "ro-rgw", ".rgw.root")
	var out usersOutput
	if err := rgwCall(t, s, actionStorageUsers, "", &out); err != nil {
		t.Fatal(err)
	}
	for _, u := range out.Users {
		if u.Buckets < 0 || len(u.BucketIDs) != u.Buckets {
			t.Errorf("%+v", u)
		}
		if u.ID == "bob" && !slices.Contains(u.BucketIDs, storage.BucketID("acme/photos")) {
			t.Errorf("bob's buckets %v", u.BucketIDs)
		}
	}
	// Without the count, the buckets are not known, and say so: -1, not zero.
	run = &rgwRunner{answer: map[string]cephcmd.Output{"bucket limit check": {ExitCode: 1, Stderr: []byte("(13) Permission denied")}}}
	s = rgwSession(run, "ro-rgw", ".rgw.root")
	if err := rgwCall(t, s, actionStorageUsers, "", &out); err != nil {
		t.Fatal(err)
	}
	for _, u := range out.Users {
		if u.Buckets != -1 || len(u.BucketIDs) != 0 {
			t.Errorf("%+v", u)
		}
	}
}

// The radosgw-admin on the node must be of the cluster's release: its commands carry that release's options. Another
// one runs no command of the cluster, and the answer says which is which.
func TestRGWRunsOnlyTheClustersRelease(t *testing.T) {
	withClock(t)
	run := &rgwRunner{binary: "19.2.9"}
	s := rgwSession(run, "ro-rgw", ".rgw.root", "default.rgw.meta")
	var out bucketsOutput
	if err := rgwCall(t, s, actionStorageBuckets, "", &out); err != nil {
		t.Fatal(err)
	}
	if out.Part.State != storage.StateUnsupported || !strings.Contains(out.Part.Reason, "19.2.9") || len(run.calls) != 1 || run.calls[0] != "--version" {
		t.Errorf("%+v %v", out.Part, run.calls)
	}
}

// A bucket without an index has no counted size: its stats say 0 and 0, which are no measure. Real output of 19.2.9.
func TestAnIndexlessBucketHasNoKnownSize(t *testing.T) {
	s := rgwSession(&rgwRunner{real: "../cephcmd/testdata/real/19.2.9/rgw", binary: "19.2.9"}, "ro-rgw", ".rgw.root", "default.rgw.meta")
	s.latest.Release.Major = 19
	for name, known := range map[string]bool{"sbx-indexless": false, "sbx-quota": true} {
		got := record(t, s, actionStorageBucket, map[string]any{"bucket": name})
		b, _ := got.Answer.(map[string]any)["bucket"].(map[string]any)
		if b == nil || b["stats_read"] != true || b["size_known"] != known {
			t.Errorf("%s: %v", name, got)
		}
		if q, _ := b["quota"].(map[string]any); !known && q != nil && fmt.Sprint(q["fill"]) != "-1" {
			t.Errorf("%s: a quota share %v", name, q["fill"])
		}
	}
}
