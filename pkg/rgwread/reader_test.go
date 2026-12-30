package rgwread

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

const dir = "../cephcmd/testdata/rgw"

// fixture reads a fixture with the fake keys put in the places that name them.
func fixture(t testing.TB, rel, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, rel, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.NewReplacer("@ACCESS@", fakeAccess, "@SECRET@", fakeSecret,
		"@SECRET_B64@", base64.StdEncoding.EncodeToString([]byte(fakeSecret))).Replace(string(b)))
}

const (
	fakeAccess = "AKIAFAKEFAKE0000042Z"
	fakeSecret = "c2VjcmV0L2Zha2Uvc2VjcmV0K2tleS9mb3IvdGVzdHM"
)

// fake serves the fixtures of one release by the words of the command.
type fake struct {
	t   testing.TB
	rel string
	// answer overrides a command, by its words after the time options ("bucket stats --bucket alpha").
	answer map[string]func() (cephcmd.Output, error)
	// file overrides the fixture of a command.
	file map[string]string

	mu      sync.Mutex
	calls   []string
	running int
	most    int
	delay   func()
}

func newFake(t testing.TB, rel string) *fake {
	return &fake{t: t, rel: rel, answer: map[string]func() (cephcmd.Output, error){}, file: map[string]string{}}
}

// words are the words and options of a vector after its head: the program and its option pairs (time bounds and the
// options of the release).
func words(argv []string) string {
	i := 1
	for i+1 < len(argv) && strings.HasPrefix(argv[i], "--") && argv[i] != "--version" {
		i += 2
	}
	return strings.Join(argv[i:len(argv)-2], " ")
}

func (f *fake) Close() error { return nil }

func (f *fake) Run(ctx context.Context, v cephcmd.Vector, l cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	if argv[0] != "radosgw-admin" {
		f.t.Errorf("program %q", argv[0])
	}
	w := words(argv)
	f.mu.Lock()
	f.calls = append(f.calls, w)
	f.running++
	f.most = max(f.most, f.running)
	f.mu.Unlock()
	if f.delay != nil {
		f.delay()
	}
	defer func() { f.mu.Lock(); f.running--; f.mu.Unlock() }()
	if fn, ok := f.answer[w]; ok {
		return fn()
	}
	name := f.file[w]
	if name == "" {
		switch {
		case strings.HasPrefix(w, "bucket stats --bucket "):
			name = "bucket_stats." + strings.ReplaceAll(strings.TrimPrefix(w, "bucket stats --bucket "), "/", "_")
		case strings.HasPrefix(w, "policy --bucket "):
			name = "policy.private"
		case strings.HasPrefix(w, "metadata get "):
			name = "instance.none"
		case strings.HasPrefix(w, "user stats "):
			name = "user_stats"
		default:
			name = strings.ReplaceAll(w, " ", "_")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, f.rel, name+".json")); err != nil {
		return cephcmd.Output{ExitCode: 2, Stderr: []byte("ERROR: no fixture for " + w + ": (2) No such file or directory")}, nil
	}
	return cephcmd.Output{Stdout: fixture(f.t, f.rel, name)}, nil
}

func (f *fake) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// clock is a clock that a sleep moves.
type clock struct {
	mu    sync.Mutex
	t     time.Time
	slept []time.Duration
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slept = append(c.slept, d)
	c.t = c.t.Add(d)
	return nil
}
func (c *clock) advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func newReader(f cephcmd.Runner, c *clock, opts ...Option) *Reader {
	return New(f, cephcmd.Tentacle, cephcmd.NewPace(c.now, c.sleep), append([]Option{WithClock(c.now)}, opts...)...)
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)} }

func fail(exit int, stderr string) func() (cephcmd.Output, error) {
	return func() (cephcmd.Output, error) { return cephcmd.Output{ExitCode: exit, Stderr: []byte(stderr)}, nil }
}

var releases = []string{"reef", "squid", "tentacle"}

func forReleases(t *testing.T, f func(t *testing.T, rel string)) {
	for _, rel := range releases {
		t.Run(rel, func(t *testing.T) { f(t, rel) })
	}
}

func byID(l storage.BucketList, id string) storage.Bucket {
	for _, b := range l.Buckets {
		if string(b.ID) == id {
			return b
		}
	}
	return storage.Bucket{}
}

func TestBucketListStates(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		f := newFake(t, rel)
		l := newReader(f, newClock()).Buckets(context.Background())
		if l.Part.State != storage.StatePartial || !strings.Contains(l.Part.Reason, "not readable") || len(l.Buckets) != 10 {
			t.Fatalf("%+v %d", l.Part, len(l.Buckets))
		}
		// Sorted by id; a tenant's bucket is "tenant/bucket"; the reshard queue marks one.
		ids := make([]string, len(l.Buckets))
		for i, b := range l.Buckets {
			ids[i] = string(b.ID)
		}
		if !slices.IsSorted(ids) || !slices.Contains(ids, "acme/photos") {
			t.Errorf("%v", ids)
		}
		if b := byID(l, "acme/photos"); b.Tenant != "acme" || b.Name != "photos" || !b.Readable {
			t.Errorf("%+v", b)
		}
		if b := byID(l, "quota"); b.Reshard != "queued" || b.StatsRead || b.Public != "unknown" {
			t.Errorf("queued: %+v", b)
		}
		var bad storage.Bucket
		for _, b := range l.Buckets {
			if !b.Readable {
				bad = b
			}
		}
		if bad.ID == "" || strings.Contains(bad.Name, "bad") || strings.Contains(string(bad.ID), "bad") || bad.Name != "(name not readable by the plugin)" {
			t.Errorf("an unreadable name is listed without it: %+v", bad)
		}
		if f.count("bucket stats") != 0 {
			t.Error("the list read stats")
		}
	})
}

func TestStatesAreFourDifferentThings(t *testing.T) {
	empty := newFake(t, "tentacle")
	empty.answer["bucket list"] = func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: []byte(`[]`)}, nil }
	l := newReader(empty, newClock()).Buckets(context.Background())
	if l.Part.State != storage.StateOK || l.Buckets == nil || len(l.Buckets) != 0 || !strings.Contains(l.Part.Reason, "no buckets") {
		t.Errorf("empty: %+v", l)
	}
	for name, tc := range map[string]struct {
		out   func() (cephcmd.Output, error)
		state storage.State
		reas  string
	}{
		"denied":      {fail(1, "ERROR: failed to list: (13) Permission denied"), storage.StateDenied, "cephx"},
		"missing":     {fail(127, "bash: radosgw-admin: command not found"), storage.StateMissing, "not on the node"},
		"unsupported": {fail(1, "unrecognized option '--x'"), storage.StateUnsupported, "does not offer"},
		"no gateway":  {fail(2, "could not init: (2) No such file or directory"), storage.StateNone, "no object gateway"},
		"timeout":     {fail(1, "monclient: get_monmap: (110) Connection timed out"), storage.StateFailed, "did not answer"},
		"transport":   {func() (cephcmd.Output, error) { return cephcmd.Output{}, fmt.Errorf("x: %w", cephcmd.ErrTransport) }, storage.StateFailed, "connection to the node was lost"},
		"too large":   {func() (cephcmd.Output, error) { return cephcmd.Output{}, cephcmd.ErrOutputTooLarge }, storage.StateFailed, "larger than"},
		"malformed":   {func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: []byte(`{"x":1}`)}, nil }, storage.StateFailed, "not understood"},
		"exit":        {fail(5, "boom"), storage.StateFailed, "exit 5"},
	} {
		f := newFake(t, "tentacle")
		f.answer["bucket list"] = tc.out
		l := newReader(f, newClock()).Buckets(context.Background())
		if l.Part.State != tc.state || !strings.Contains(l.Part.Reason, tc.reas) || len(l.Buckets) != 0 || l.Buckets == nil {
			t.Errorf("%s: %+v", name, l.Part)
		}
	}
	// The users page says which right it lacks, which the buckets page does not.
	f := newFake(t, "tentacle")
	f.answer["user list"] = fail(1, "(13) Permission denied")
	u := newReader(f, newClock()).Users(context.Background())
	if u.Part.State != storage.StateDenied || !strings.Contains(u.Part.Reason, "users.uid") || u.Users == nil {
		t.Errorf("users: %+v", u.Part)
	}
}

func TestDetailsOfABucket(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		f := newFake(t, rel)
		r := newReader(f, newClock())
		get := func(tenant, name string) storage.Bucket {
			ref, err := cephcmd.NewBucketRef(tenant, name)
			if err != nil {
				t.Fatal(err)
			}
			d, err := r.Bucket(context.Background(), ref)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return d.Bucket
		}
		a := get("", "alpha")
		if !a.StatsRead || a.Owner != "alice" || a.Bytes != 5120 || a.Objects != 3 || a.Shards != 11 || a.Versioning != "off" || a.ObjectLock ||
			a.Placement != "default-placement" || a.Created != "2026-12-20T10:11:12Z" || a.FillStatus != "OK" || a.Reshard != "" || a.Quota.Fill != -1 || a.Quota.Enabled {
			t.Errorf("%+v", a)
		}
		if p := get("acme", "photos"); p.Tenant != "acme" || p.Owner != "acme$bob" || p.Bytes != 2<<40 || p.Shards != 101 || p.FillStatus != "OK" || p.ID != "acme/photos" {
			t.Errorf("tenant %+v", p)
		}
		if f.count("bucket stats --bucket acme/photos") != 1 || f.count("bucket stats --bucket photos") != 0 {
			t.Errorf("a tenant bucket is asked for as tenant/bucket: %v", f.calls)
		}
		if v := get("", "versioned"); v.Versioning != "enabled" || v.ObjectLock {
			t.Errorf("%+v", v)
		}
		if v := get("", "locked"); !v.ObjectLock {
			t.Errorf("%+v", v)
		}
		if v := get("", "suspended"); v.Versioning != "suspended" {
			t.Errorf("%+v", v)
		}
		// A quota with limits and how full it is: 500 of 1000 bytes, 60 of 50 objects: over.
		if q := get("", "quota").Quota; !q.Enabled || q.MaxBytes != 1000 || q.MaxObjects != 50 || q.Fill != 1.2 {
			t.Errorf("%+v", q)
		}
		// A quota that is on without a limit has no fill; -1 stays -1.
		if q := get("", "huge"); q.Quota.Fill != -1 || !q.Quota.Enabled || q.Quota.MaxBytes != -1 || q.Bytes != 9007199254740993 {
			t.Errorf("%+v", q)
		}
		if e := get("", "epoch"); e.Created != "" {
			t.Errorf("a bucket without a creation time: %q", e.Created)
		}
		if il := get("", "indexless"); il.FillStatus != "indexless" || il.Shards != 0 || il.Bytes != 0 {
			t.Errorf("%+v", il)
		}
		// 300,000 entries in 1 shard: over the limit, and needed; a reshard in progress says so (Ceph 20).
		rs := get("", "resharding")
		if !strings.HasPrefix(rs.FillStatus, "OVER") || (rel == "tentacle") != (rs.Reshard == "in-progress") || (rel != "tentacle") != (rs.Reshard == "needed") {
			t.Errorf("%+v", rs)
		}
	})
}

func TestFillStatus(t *testing.T) {
	for _, tc := range []struct {
		entries, shards uint64
		want            string
	}{{0, 0, "OK"}, {102399, 1, "WARN 99%"}, {92159, 1, "OK"}, {92160, 1, "WARN 90%"}, {102400, 1, "WARN 100%"}, {102401 * 11, 11, "OVER 100%"}, {204800, 0, "OVER 200%"}} {
		if got := fill(tc.entries, tc.shards); got != tc.want && (tc.want != "OVER 100%" || got != "WARN 100%") {
			t.Errorf("%d in %d: %s, want %s", tc.entries, tc.shards, got, tc.want)
		}
	}
}

func TestPublicIsOnlyWhatProvesIt(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		for name, tc := range map[string]struct {
			acl, inst string
			want      string
		}{
			"private":            {"private", "none", "no"},
			"acl public":         {"public", "none", "acl"},
			"acl public + deny":  {"public", "deny", "acl"},
			"policy public":      {"private", "public", "policy"},
			"policy star":        {"private", "star", "policy"},
			"policy condition":   {"private", "condition", "unknown"},
			"policy deny":        {"private", "deny", "unknown"},
			"authenticated":      {"auth", "none", "authenticated"},
			"read_acp only":      {"acponly", "none", "no"},
			"not public policy":  {"private", "private", "no"},
			"ignore public acls": {"public", "pab", "unknown"},
			"restrict policy":    {"private", "pabpublic", "unknown"},
		} {
			f := newFake(t, rel)
			f.file["policy --bucket alpha"] = "policy." + tc.acl
			f.file["metadata get bucket.instance:alpha:"+stats(t, rel, "alpha")] = "instance." + tc.inst
			d, err := newReader(f, newClock()).Bucket(context.Background(), cephcmd.BucketRef{Bucket: "alpha"})
			if err != nil || d.Bucket.Public != tc.want || d.PublicWhy == "" {
				t.Errorf("%s: %q %v (%s)", name, d.Bucket.Public, err, d.PublicWhy)
			}
		}
	})
}

func stats(t *testing.T, rel, name string) string {
	var s struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(fixture(t, rel, "bucket_stats."+name), &s); err != nil {
		t.Fatal(err)
	}
	return s.ID
}

// A policy that cannot be read is not "not public": it is unknown, and the reason says why.
func TestUnreadablePolicyIsSaid(t *testing.T) {
	for name, tc := range map[string]struct{ cmd, want string }{
		"acl denied":      {"policy --bucket alpha", "the ACL could not be read: denied by cephx"},
		"instance denied": {"metadata get bucket.instance:alpha:" + stats(t, "tentacle", "alpha"), "the bucket policy could not be read: denied by cephx"},
	} {
		f := newFake(t, "tentacle")
		f.answer[tc.cmd] = fail(1, "(13) Permission denied")
		d, err := newReader(f, newClock()).Bucket(context.Background(), cephcmd.BucketRef{Bucket: "alpha"})
		if err != nil || d.Bucket.Public != "unknown" || !strings.Contains(d.PublicWhy, tc.want) || !d.Bucket.StatsRead || d.Bucket.Owner != "alice" {
			t.Errorf("%s: %+v %q %v", name, d.Bucket, d.PublicWhy, err)
		}
	}
	// A public ACL is proof even when the policy cannot be read.
	f := newFake(t, "tentacle")
	f.file["policy --bucket alpha"] = "policy.public"
	f.answer["metadata get bucket.instance:alpha:"+stats(t, "tentacle", "alpha")] = fail(1, "(13) Permission denied")
	if d, _ := newReader(f, newClock()).Bucket(context.Background(), cephcmd.BucketRef{Bucket: "alpha"}); d.Bucket.Public != "acl" {
		t.Errorf("%+v", d)
	}
	// A bucket that is gone: stats says not found, the error is typed.
	g := newFake(t, "tentacle")
	g.answer["bucket stats --bucket alpha"] = fail(2, "failure: (2) No such file or directory")
	_, err := newReader(g, newClock()).Bucket(context.Background(), cephcmd.BucketRef{Bucket: "alpha"})
	if !errors.Is(err, cephcmd.ErrNotFound) {
		t.Errorf("%v", err)
	}
}

func TestDetailsRoundAndFailures(t *testing.T) {
	f := newFake(t, "tentacle")
	f.answer["bucket stats --bucket locked"] = fail(1, "boom")
	r := newReader(f, newClock())
	ids := []storage.BucketID{"alpha", "locked", "versioned", "quota", "epoch"}
	if n := r.Details(context.Background(), ids, 3); n != 3 {
		t.Fatalf("read %d", n)
	}
	l := r.Buckets(context.Background())
	if !byID(l, "alpha").StatsRead || byID(l, "locked").StatsRead || !byID(l, "versioned").StatsRead || byID(l, "quota").StatsRead {
		t.Errorf("only the first three were tried")
	}
	if l.Part.State != storage.StatePartial || !strings.Contains(l.Part.Reason, "details of 1 bucket could not be read") {
		t.Errorf("%+v", l.Part)
	}
	// Nothing is read twice; a failure is not tried again for 15 seconds.
	before := len(f.calls)
	r.Details(context.Background(), ids[:3], 10)
	if len(f.calls) != before {
		t.Errorf("read again: %v", f.calls[before:])
	}
	// An id that is no bucket is never put in a command.
	if n := r.Details(context.Background(), []storage.BucketID{"unreadable:00000001", "a b", "--x"}, 10); n != 0 {
		t.Errorf("read %d", n)
	}
}

func TestUsers(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		f := newFake(t, rel)
		r := newReader(f, newClock())
		u := r.Users(context.Background())
		if u.Part.State != storage.StateOK || len(u.Users) != 3 {
			t.Fatalf("%+v", u)
		}
		byName := map[string]storage.S3User{}
		for _, x := range u.Users {
			byName[x.Tenant+"$"+x.ID] = x
		}
		if x := byName["acme$bob"]; x.Buckets != 1 || x.Tenant != "acme" || x.ID != "bob" || x.StatsRead {
			t.Errorf("%+v", x)
		}
		if byName["$alice"].Buckets != 2 || byName["$carol"].Buckets != 0 {
			t.Errorf("%+v", byName)
		}
		if n := r.UserStats(context.Background(), []string{"alice", UserKey("acme", "bob")}, 10); n != 2 {
			t.Fatalf("%d", n)
		}
		u = r.Users(context.Background())
		for _, x := range u.Users {
			if x.ID != "carol" && (!x.StatsRead || x.Bytes != 5120 || x.Objects != 3 || x.LastSync == "") {
				t.Errorf("%+v", x)
			}
		}
		if f.count("user stats --uid bob --tenant acme") != 1 {
			t.Errorf("%v", f.calls)
		}
		for _, c := range f.calls {
			if strings.Contains(c, "sync") || strings.Contains(c, "user info") {
				t.Errorf("%s", c)
			}
		}
	})
	// Without the count of buckets the users are still listed, with -1.
	f := newFake(t, "tentacle")
	f.answer["bucket limit check"] = fail(1, "(13) Permission denied")
	u := newReader(f, newClock()).Users(context.Background())
	if u.Part.State != storage.StatePartial || len(u.Users) != 3 || u.Users[0].Buckets != -1 {
		t.Errorf("%+v", u)
	}
}

func TestLimitsOf2000(t *testing.T) {
	f := newFake(t, "tentacle")
	var names []string
	for i := range 2500 {
		names = append(names, fmt.Sprintf("b%05d", i))
	}
	raw, _ := json.Marshal(names)
	f.answer["bucket list"] = func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: raw}, nil }
	l := newReader(f, newClock()).Buckets(context.Background())
	if len(l.Buckets) != MaxBuckets || l.Part.State != storage.StatePartial || !strings.Contains(l.Part.Reason, "2500 buckets") || l.Buckets[MaxBuckets-1].ID != "b01999" {
		t.Errorf("%d %+v", len(l.Buckets), l.Part)
	}
	var users []string
	for i := range 2500 {
		users = append(users, fmt.Sprintf("u%05d", i))
	}
	raw, _ = json.Marshal(users)
	f.answer["user list"] = func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: raw}, nil }
	if u := newReader(f, newClock()).Users(context.Background()); len(u.Users) != MaxUsers || u.Part.State != storage.StatePartial {
		t.Errorf("%d %+v", len(u.Users), u.Part)
	}
}

func TestThirtyCommandsAMinuteOneAtATime(t *testing.T) {
	f := newFake(t, "tentacle")
	c := newClock()
	var raw []string
	for i := range 40 {
		raw = append(raw, fmt.Sprintf("b%02d", i))
	}
	r := newReader(f, c)
	f.answer["bucket list"] = func() (cephcmd.Output, error) {
		b, _ := json.Marshal(raw)
		return cephcmd.Output{Stdout: b}, nil
	}
	f.file["bucket stats --bucket b00"] = "bucket_stats.alpha"
	f.answer["reshard list"] = func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: []byte("[]")}, nil }
	var ids []storage.BucketID
	for i := range 40 {
		id := fmt.Sprintf("b%02d", i)
		ids = append(ids, storage.BucketID(id))
		f.file["bucket stats --bucket "+id] = "bucket_stats.alpha"
	}
	f.delay = func() { time.Sleep(time.Millisecond) }
	// Two callers at once: the commands never overlap.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); r.Details(context.Background(), ids[:10], 10) }()
	}
	wg.Wait()
	if f.most != 1 {
		t.Errorf("%d commands ran at once", f.most)
	}
	// 10 buckets read: 10 stats + 10 acl + 10 instance = 30 commands of a list: the 25th waits for the first minute to
	// pass, for a list leaves cephcmd.PaceReserve commands of a minute to an opened bucket.
	if len(c.slept) == 0 {
		t.Fatal("the 25th command of a list did not wait")
	}
	for _, d := range c.slept {
		if d <= 0 || d > time.Minute {
			t.Errorf("waited %s", d)
		}
	}
}

func TestAnswersAreCachedForAMinute(t *testing.T) {
	f := newFake(t, "tentacle")
	c := newClock()
	r := newReader(f, c)
	r.Buckets(context.Background())
	r.Buckets(context.Background())
	if f.count("bucket list") != 1 || f.count("reshard list") != 1 {
		t.Fatalf("%v", f.calls)
	}
	c.advance(59 * time.Second)
	r.Buckets(context.Background())
	if f.count("bucket list") != 1 {
		t.Error("read again within 60 s")
	}
	c.advance(2 * time.Second)
	r.Buckets(context.Background())
	if f.count("bucket list") != 2 {
		t.Error("not read again after 60 s")
	}
	// A failure is kept for 15 seconds, so that a page that polls does not hammer a refused user.
	g := newFake(t, "tentacle")
	g.answer["bucket list"] = fail(1, "(13) Permission denied")
	r = newReader(g, c)
	r.Buckets(context.Background())
	r.Buckets(context.Background())
	c.advance(10 * time.Second)
	r.Buckets(context.Background())
	if g.count("bucket list") != 1 {
		t.Errorf("a failure was read again within 15 s")
	}
	c.advance(6 * time.Second)
	r.Buckets(context.Background())
	if g.count("bucket list") != 2 {
		t.Error("a failure was kept for ever")
	}
}

func TestConcurrentReadersShareOneCommand(t *testing.T) {
	f := newFake(t, "tentacle")
	f.delay = func() { time.Sleep(20 * time.Millisecond) }
	r := newReader(f, newClock())
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); r.Buckets(context.Background()) }()
	}
	wg.Wait()
	if f.count("bucket list") != 1 {
		t.Errorf("%d reads of the list", f.count("bucket list"))
	}
}

func TestCanceledReadIsNotKept(t *testing.T) {
	f := newFake(t, "tentacle")
	r := newReader(f, newClock())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if l := r.Buckets(ctx); l.Part.State != storage.StateFailed || !strings.Contains(l.Part.Reason, "stopped") {
		t.Errorf("%+v", l.Part)
	}
	if l := r.Buckets(context.Background()); l.Part.State == storage.StateFailed || len(l.Buckets) == 0 {
		t.Errorf("a canceled read was kept: %+v", l.Part)
	}
}

func pool(name string, apps ...string) cluster.Pool {
	return cluster.Pool{Name: name, Applications: apps}
}

func TestGateway(t *testing.T) {
	ctx := context.Background()
	// No pool of a gateway: no command, and a state of its own.
	f := newFake(t, "tentacle")
	g := newReader(f, newClock()).Gateway(ctx, &cluster.Snapshot{Pools: []cluster.Pool{pool("rbd", "rbd"), pool("cephfs.data", "cephfs")}})
	if g.Part.State != storage.StateNone || g.Present || len(f.calls) != 0 || g.Zones == nil {
		t.Errorf("%+v %v", g, f.calls)
	}
	snap := &cluster.Snapshot{Pools: []cluster.Pool{pool(".rgw.root", "rgw"), pool("default.rgw.meta", "rgw"), pool("rbd", "rbd")}}
	g = newReader(f, newClock()).Gateway(ctx, snap)
	if g.Part.State != storage.StateOK || !g.Present || g.Zone != "default" || !slices.Equal(g.Zonegroups, []string{"default"}) || g.Realms == nil {
		t.Errorf("%+v", g)
	}
	// The application alone shows a gateway, whatever the pools are called.
	g = newReader(f, newClock()).Gateway(ctx, &cluster.Snapshot{Pools: []cluster.Pool{pool("objects", "rgw")}})
	if !g.Present {
		t.Errorf("%+v", g)
	}
	// Several zones: the default is an id, so no name is guessed.
	m := newFake(t, "tentacle")
	m.answer["zone list"] = func() (cephcmd.Output, error) {
		return cephcmd.Output{Stdout: []byte(`{"default_info":"x","zones":["a","b"]}`)}, nil
	}
	if g := newReader(m, newClock()).Gateway(ctx, snap); g.Zone != "" || len(g.Zones) != 2 {
		t.Errorf("%+v", g)
	}
	// One list refused: partial. All refused: denied.
	p := newFake(t, "tentacle")
	p.answer["realm list"] = fail(1, "(13) Permission denied")
	if g := newReader(p, newClock()).Gateway(ctx, snap); g.Part.State != storage.StatePartial || !strings.Contains(g.Part.Reason, "realms") || !g.Present {
		t.Errorf("%+v", g.Part)
	}
	for _, w := range []string{"realm list", "zonegroup list", "zone list"} {
		p.answer[w] = fail(1, "(13) Permission denied")
	}
	if g := newReader(p, newClock()).Gateway(ctx, snap); g.Part.State != storage.StateDenied || !g.Present {
		t.Errorf("%+v", g.Part)
	}
	if g := newReader(f, newClock()).Gateway(ctx, nil); g.Part.State != storage.StateFailed {
		t.Errorf("%+v", g.Part)
	}
}

// The keys: every place where Ceph could print one holds the fake keys (the fixtures, and what a failing command
// writes to standard error and standard output). Neither key may reach a record, an answer, an error text, a reason or
// a log line.
func TestNoKeyReachesAnything(t *testing.T) {
	secrets := []string{fakeAccess, fakeSecret, base64.StdEncoding.EncodeToString([]byte(fakeSecret)), base64.StdEncoding.EncodeToString([]byte(fakeAccess)), "SHORTCUSTOMKEY"}
	leak := func(what, text string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(strings.ToLower(text), strings.ToLower(s)) {
				t.Errorf("%s holds a key: %.300s", what, text)
			}
		}
	}
	ctx := context.Background()
	collect := func(f *fake, rel string) {
		var logs bytes.Buffer
		r := newReader(f, newClock(), WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
		snap := &cluster.Snapshot{Pools: []cluster.Pool{pool(".rgw.root", "rgw"), pool("default.rgw.meta", "rgw")}}
		var texts []string
		add := func(v any) { b, _ := json.Marshal(v); texts = append(texts, string(b)) }
		add(r.Gateway(ctx, snap))
		bl := r.Buckets(ctx)
		add(bl)
		for _, b := range bl.Buckets {
			if b.Readable {
				ref, _ := cephcmd.NewBucketRef(b.Tenant, b.Name)
				d, err := r.Bucket(ctx, ref)
				add(d)
				if err != nil {
					texts = append(texts, err.Error())
				}
			}
		}
		r.Details(ctx, []storage.BucketID{"alpha"}, 5)
		add(r.Buckets(ctx))
		ul := r.Users(ctx)
		add(ul)
		var raws []string
		for _, u := range ul.Users {
			raws = append(raws, UserKey(u.Tenant, u.ID))
		}
		r.UserStats(ctx, raws, 5)
		add(r.Users(ctx))
		for _, tx := range texts {
			leak(rel, tx)
		}
		leak(rel+" log", logs.String())
		if logs.Len() == 0 {
			t.Error("the log is empty: the test proves nothing")
		}
	}
	forReleases(t, func(t *testing.T, rel string) {
		// The fixtures: stats, tags, ACL owner names, attributes of the bucket instance, keys of the owner.
		f := newFake(t, rel)
		f.file["policy --bucket alpha"] = "policy.public"
		f.file["metadata get bucket.instance:alpha:"+stats(t, rel, "alpha")] = "instance.pabpublic"
		collect(f, rel)
		// Every command fails and writes keys to standard error, in every form: first line, later line, JSON, key=value.
		stderr := "ERROR: failed: access_key=" + fakeAccess + "\n\"secret_key\": \"" + fakeSecret + "\"\n  access_key: SHORTCUSTOMKEY\nsecret_key = SHORTCUSTOMKEY (13) Permission denied"
		bad := newFake(t, rel)
		for _, w := range []string{"bucket list", "reshard list", "user list", "bucket limit check", "realm list", "zonegroup list", "zone list"} {
			bad.answer[w] = fail(1, stderr)
		}
		collect(bad, rel)
		// Every command succeeds with output that is not JSON and holds keys, or is JSON of the wrong shape.
		junk := newFake(t, rel)
		for _, w := range []string{"bucket list", "reshard list", "user list", "bucket limit check", "realm list", "zonegroup list", "zone list"} {
			body := fmt.Sprintf(`{"%s":"%s","secret_key":"%s","access_key":"SHORTCUSTOMKEY"} %s`, fakeAccess, fakeSecret, fakeSecret, fakeSecret)
			junk.answer[w] = func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: []byte(body)}, nil }
		}
		collect(junk, rel)
		// Stats of a bucket whose usage holds a category named like a key.
		cat := newFake(t, rel)
		cat.answer["bucket stats --bucket alpha"] = func() (cephcmd.Output, error) {
			return cephcmd.Output{Stdout: []byte(`{"bucket":"alpha","id":"i","versioning":"off","owner":"alice","usage":{"` + fakeAccess + `":{"size":"` + fakeSecret + `"}}}`)}, nil
		}
		collect(cat, rel)
	})
}

// At 30 commands a minute a page of buckets takes longer to read than the cache keeps an answer. An old answer is
// still shown, and is read again only after the buckets that were never read.
func TestOldDetailsAreShownAndRefreshedLast(t *testing.T) {
	f := newFake(t, "tentacle")
	c := newClock()
	r := newReader(f, c)
	ctx := context.Background()
	r.Details(ctx, []storage.BucketID{"alpha"}, 1)
	c.advance(10 * time.Minute)
	l := r.Buckets(ctx)
	if !byID(l, "alpha").StatsRead || byID(l, "alpha").Owner != "alice" {
		t.Fatalf("an old answer is not shown: %+v", byID(l, "alpha"))
	}
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
	if n := r.Details(ctx, []storage.BucketID{"alpha", "quota"}, 1); n != 1 || f.count("bucket stats --bucket quota") != 1 || f.count("bucket stats --bucket alpha") != 0 {
		t.Errorf("the unread bucket comes first: %d %v", n, f.calls)
	}
	if n := r.Details(ctx, []storage.BucketID{"alpha", "quota"}, 1); n != 1 || f.count("bucket stats --bucket alpha") != 1 {
		t.Errorf("then the old one: %d %v", n, f.calls)
	}
	// A bucket that is gone from the list is forgotten.
	f.answer["bucket list"] = func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: []byte(`["quota"]`)}, nil }
	c.advance(2 * time.Minute)
	l = r.Buckets(ctx)
	if len(l.Buckets) != 1 {
		t.Fatalf("%+v", l.Buckets)
	}
	if _, k, _ := r.knownDetail(cephcmd.BucketRef{Bucket: "alpha"}); k != unknown {
		t.Error("a deleted bucket stays in the cache")
	}
}

// The output of the real radosgw-admin of Ceph 19.2.9 and 20.2.5, sanitized (testdata/real/<version>/rgw): one bucket
// of each kind, made with S3 calls. What the reader makes of it is what the gateway was told. Ceph 18 runs no
// radosgw-admin (cephcmd.RGWRelease); its output is only decoded (pkg/cephcmd).
func TestRealGatewayOutput(t *testing.T) {
	for _, version := range []string{"19.2.9", "20.2.5"} {
		t.Run(version, func(t *testing.T) { realGateway(t, version) })
	}
}

func realGateway(t *testing.T, version string) {
	f := newFake(t, "../real/"+version+"/rgw")
	f.file["user stats --uid sbx-alice"] = "user_stats.sbx-alice"
	f.file["user stats --uid sbx-bob --tenant sbt"] = "user_stats.sbt_sbx-bob"
	for _, b := range []string{"sbt/sbx-photos", "sbx-auth", "sbx-condition", "sbx-indexless", "sbx-lock", "sbx-many", "sbx-pab", "sbx-private", "sbx-public-acl", "sbx-public-policy", "sbx-quota", "sbx-suspended", "sbx-versioned"} {
		file := strings.ReplaceAll(b, "/", "_")
		f.file["policy --bucket "+b] = "policy." + file
		st, err := cephcmd.RGWBucketStatsOf(cephcmd.BucketRef{Bucket: b})
		if strings.Contains(b, "/") {
			tenant, name, _ := strings.Cut(b, "/")
			st, err = cephcmd.RGWBucketStatsOf(cephcmd.BucketRef{Tenant: tenant, Bucket: name})
		}
		if err != nil {
			t.Fatal(err)
		}
		v, err := st.Decode(fixture(t, f.rel, "bucket_stats."+file))
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		f.file["metadata get bucket.instance:"+b+":"+v.ID] = "instance." + file
	}
	r := newReader(f, newClock())
	ctx := context.Background()
	list := r.Buckets(ctx)
	if list.Part.State != storage.StateOK || len(list.Buckets) != 13 {
		t.Fatalf("%+v %d", list.Part, len(list.Buckets))
	}
	got := map[storage.BucketID]storage.Bucket{}
	for _, b := range list.Buckets {
		ref := cephcmd.BucketRef{Tenant: b.Tenant, Bucket: b.Name}
		d, err := r.Bucket(ctx, ref)
		if err != nil {
			t.Fatalf("%s: %v", b.ID, err)
		}
		got[b.ID] = d.Bucket
	}
	for id, want := range map[storage.BucketID]string{
		"sbx-public-acl": "acl", "sbx-public-policy": "policy", "sbx-auth": "authenticated", "sbx-condition": "unknown",
		"sbx-pab": "unknown", "sbx-private": "no", "sbt/sbx-photos": "no",
	} {
		if got[id].Public != want {
			t.Errorf("%s: public %q, want %q", id, got[id].Public, want)
		}
	}
	if b := got["sbt/sbx-photos"]; b.Owner != "sbt$sbx-bob" || b.Objects != 5 || b.Bytes != 5120 {
		t.Errorf("tenant bucket %+v", b)
	}
	if b := got["sbx-indexless"]; b.FillStatus != "indexless" || b.Shards != 0 {
		t.Errorf("indexless %+v", b)
	}
	if b := got["sbx-quota"]; !b.Quota.Enabled || b.Quota.MaxObjects != 10 || b.Quota.Fill != 1.2 {
		t.Errorf("quota %+v", b.Quota)
	}
	if got["sbx-suspended"].Versioning != "suspended" || got["sbx-versioned"].Versioning != "enabled" || !got["sbx-lock"].ObjectLock {
		t.Errorf("versioning or lock %+v %+v %+v", got["sbx-suspended"], got["sbx-versioned"], got["sbx-lock"])
	}
	for _, b := range r.Buckets(ctx).Buckets {
		if (b.ID == "sbx-many") != (b.Reshard == "queued") {
			t.Errorf("%s: reshard %q", b.ID, b.Reshard)
		}
	}
	users := r.Users(ctx)
	if users.Part.State != storage.StateOK || len(users.Users) != 2 {
		t.Fatalf("%+v", users)
	}
	if n := r.UserStats(ctx, []string{"sbx-alice", "sbt$sbx-bob"}, 2); n != 2 {
		t.Fatalf("user stats read %d", n)
	}
	users = r.Users(ctx)
	for _, u := range users.Users {
		if !u.StatsRead || (u.ID == "sbx-alice" && (u.Bytes != 224256 || u.Objects != 219)) || (u.ID == "sbx-bob" && u.Bytes != 5120) {
			t.Errorf("stats %+v", u)
		}
		// limit check skips the indexless bucket: alice has 12, 11 are counted.
		if (u.ID == "sbx-alice" && u.Buckets != 11) || (u.ID == "sbx-bob" && (u.Tenant != "sbt" || u.Buckets != 1)) {
			t.Errorf("%+v", u)
		}
	}
}

// A grant that lets everybody, or every user of the gateway, rewrite the ACL (WRITE_ACP) is a way in: whoever has it
// can grant itself read. It counts like a read or write grant, with its own reason.
func TestWriteACPIsAWayIn(t *testing.T) {
	acl := func(group int) func() (cephcmd.Output, error) {
		return func() (cephcmd.Output, error) {
			return cephcmd.Output{Stdout: []byte(fmt.Sprintf(`{"acl":{"acl_user_map":[],"acl_group_map":[{"group":%d,"acl":8}],"grant_map":[]},"owner":{"id":"alice","display_name":"Alice"}}`, group))}, nil
		}
	}
	for group, want := range map[int]string{cephcmd.ACLGroupAllUsers: "acl", cephcmd.ACLGroupAuthenticatedUsers: "authenticated"} {
		f := newFake(t, "tentacle")
		f.answer["policy --bucket alpha"] = acl(group)
		d, err := newReader(f, newClock()).Bucket(context.Background(), cephcmd.BucketRef{Bucket: "alpha"})
		if err != nil {
			t.Fatal(err)
		}
		if d.Bucket.Public != want || !strings.Contains(d.PublicWhy, "rewrite the ACL") {
			t.Errorf("group %d: %q, %q", group, d.Bucket.Public, d.PublicWhy)
		}
	}
}

// A grant to read the ACL itself is a grant, but no way in: the bucket is not public by it, and the reason says it.
func TestReadACPIsAGrantButNoWayIn(t *testing.T) {
	f := newFake(t, "tentacle")
	f.answer["policy --bucket alpha"] = func() (cephcmd.Output, error) {
		return cephcmd.Output{Stdout: []byte(`{"acl":{"acl_user_map":[],"acl_group_map":[{"group":1,"acl":4}],"grant_map":[]},"owner":{"id":"alice","display_name":"Alice"}}`)}, nil
	}
	d, err := newReader(f, newClock()).Bucket(context.Background(), cephcmd.BucketRef{Bucket: "alpha"})
	if err != nil || d.Bucket.Public != "no" || !strings.Contains(d.PublicWhy, "READ_ACP") {
		t.Errorf("%q %q %v", d.Bucket.Public, d.PublicWhy, err)
	}
}

// A user that bucket limit check does not print is not a user without buckets: its count is not known.
func TestAUserMissingFromLimitCheckIsNotKnown(t *testing.T) {
	f := newFake(t, "tentacle")
	f.answer["bucket limit check"] = func() (cephcmd.Output, error) {
		return cephcmd.Output{Stdout: []byte(`[{"user_id":"alice","buckets":[]}]`)}, nil
	}
	for _, u := range newReader(f, newClock()).Users(context.Background()).Users {
		switch {
		case u.ID == "alice" && (u.Buckets != 0 || len(u.BucketIDs) != 0):
			t.Errorf("alice, printed with no bucket: %+v", u)
		case u.ID != "alice" && u.Buckets != -1:
			t.Errorf("%s, not printed: %+v", u.ID, u)
		}
	}
}

type nodeRunner struct {
	*fake
	node string
}

func (n *nodeRunner) Node() string { return n.node }

// The release of radosgw-admin belongs to the node: a runner that moved to another node is asked again.
func TestTheBinaryIsProvenPerNode(t *testing.T) {
	f := newFake(t, "tentacle")
	f.answer["--version"] = func() (cephcmd.Output, error) {
		return cephcmd.Output{Stdout: []byte("ceph version 20.2.5 (0000000000000000000000000000000000000000) tentacle (stable)\n")}, nil
	}
	n := &nodeRunner{fake: f, node: "a"}
	r := newReader(n, newClock())
	for range 2 {
		if _, err := r.Binary(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	n.node = "b"
	if _, err := r.Binary(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.count("--version"); got != 2 {
		t.Errorf("asked %d times for two nodes", got)
	}
}
