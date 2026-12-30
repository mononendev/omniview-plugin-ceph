package rbdread

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// fakeRBD is an rbd tool on a cluster that holds pools, namespaces and images. It records every vector it runs, and
// it checks that the reader never runs what the plugin must not run.
type fakeRBD struct {
	t  *testing.T
	mu sync.Mutex
	// images[pool][namespace][name] is the info of an image; a nil entry is an image that rbd ls lists and info finds gone.
	images     map[string]map[string]map[string]*cephcmd.RBDInfo
	namespaces map[string][]string
	snaps      map[string][]cephcmd.RBDSnap
	children   map[string][]cephcmd.RBDChild
	watchers   map[string][]cephcmd.RBDWatcher
	trash      map[string][]cephcmd.RBDTrash
	mirror     map[string]cephcmd.RBDMirrorStatus
	du         map[string]cephcmd.RBDDu
	// refuse maps "<command> <pool>" or "<command>" to the exit code and stderr of a failure.
	refuse map[string]fail
	// hang: a command that blocks until its context ends.
	hang  map[string]bool
	calls []string
	argvs [][]string
	// clock is moved by the wait of the reader.
	clock *fakeClock
	// starts are the clock times of the commands.
	starts []time.Time
}

type fail struct {
	exit   int
	stderr string
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.advance(d)
	return nil
}

func newFake(t *testing.T) *fakeRBD {
	return &fakeRBD{
		t: t, images: map[string]map[string]map[string]*cephcmd.RBDInfo{}, namespaces: map[string][]string{}, snaps: map[string][]cephcmd.RBDSnap{},
		children: map[string][]cephcmd.RBDChild{}, watchers: map[string][]cephcmd.RBDWatcher{}, trash: map[string][]cephcmd.RBDTrash{},
		mirror: map[string]cephcmd.RBDMirrorStatus{}, du: map[string]cephcmd.RBDDu{}, refuse: map[string]fail{}, hang: map[string]bool{},
		clock: &fakeClock{t: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)},
	}
}

func fastDiff() []string { return []string{"layering", "exclusive-lock", "object-map", "fast-diff"} }

func info(name string, size uint64, features ...string) *cephcmd.RBDInfo {
	return &cephcmd.RBDInfo{Name: name, ID: "id-" + name, Size: size, ObjectSize: 4 << 20, Format: 2, Features: features}
}

func (f *fakeRBD) add(pool, ns, name string, i *cephcmd.RBDInfo) {
	if f.images[pool] == nil {
		f.images[pool] = map[string]map[string]*cephcmd.RBDInfo{}
	}
	if f.images[pool][ns] == nil {
		f.images[pool][ns] = map[string]*cephcmd.RBDInfo{}
	}
	f.images[pool][ns][name] = i
}

func (f *fakeRBD) Close() error { return nil }

func (f *fakeRBD) Run(ctx context.Context, v cephcmd.Vector, _ cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	f.mu.Lock()
	f.argvs = append(f.argvs, slices.Clone(argv))
	f.starts = append(f.starts, f.clock.now())
	f.mu.Unlock()
	if argv[0] != "rbd" || len(argv) < 9 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		f.t.Errorf("not a vector of the rbd table: %v", argv)
		return cephcmd.Output{ExitCode: 2}, nil
	}
	rest := argv[7 : len(argv)-2]
	opts := map[string]string{}
	var words []string
	for i := 0; i < len(rest); i++ {
		if strings.HasPrefix(rest[i], "--") && rest[i] != "--all" && rest[i] != "--long" {
			opts[rest[i]] = rest[i+1]
			i++
		} else {
			words = append(words, rest[i])
		}
	}
	for _, w := range words {
		if w == "-l" || w == "--long-format" {
			f.t.Errorf("a long listing was asked for: %v", argv)
		}
	}
	cmd, pool, ns, img := strings.Join(words, " "), opts["--pool"], opts["--namespace"], opts["--image"]
	f.mu.Lock()
	f.calls = append(f.calls, cmd+" "+pool+"/"+ns+"/"+img)
	hang := f.hang[cmd] || f.hang[cmd+" "+pool]
	refuse, refused := f.refuse[cmd+" "+pool]
	if !refused {
		refuse, refused = f.refuse[cmd]
	}
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return cephcmd.Output{}, ctx.Err()
	}
	if refused {
		return cephcmd.Output{ExitCode: refuse.exit, Stderr: []byte(refuse.stderr)}, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := pool + "/" + ns + "/" + img
	out := func(v any) (cephcmd.Output, error) {
		b, err := json.Marshal(v)
		if err != nil {
			f.t.Fatal(err)
		}
		return cephcmd.Output{Stdout: b}, nil
	}
	switch cmd {
	case "namespace ls":
		list := []cephcmd.RBDNamespace{}
		for _, n := range f.namespaces[pool] {
			list = append(list, cephcmd.RBDNamespace{Name: n})
		}
		return out(list)
	case "ls":
		names := []string{}
		for n := range f.images[pool][ns] {
			names = append(names, n)
		}
		sort.Strings(names)
		return out(names)
	case "info":
		i := f.images[pool][ns][img]
		if i == nil {
			return cephcmd.Output{ExitCode: 2, Stderr: []byte("rbd: error opening image " + img + ": (2) No such file or directory")}, nil
		}
		return out(i)
	case "snap ls --all":
		return out(orEmpty(f.snaps[key]))
	case "children --all":
		return out(orEmpty(f.children[key]))
	case "status":
		return out(cephcmd.RBDStatus{Watchers: orEmpty(f.watchers[key])})
	case "du":
		d, ok := f.du[key]
		if !ok {
			f.t.Errorf("du asked for %s", key)
		}
		return out(d)
	case "trash ls --all --long":
		return out(orEmpty(f.trash[pool+"/"+ns]))
	case "mirror pool status":
		m, ok := f.mirror[pool+"/"+ns]
		if !ok {
			return cephcmd.Output{ExitCode: 22, Stderr: []byte("rbd: mirroring not enabled on the pool")}, nil
		}
		return out(m)
	}
	f.t.Errorf("unexpected command %q", cmd)
	return cephcmd.Output{ExitCode: 22, Stderr: []byte("unknown command")}, nil
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (f *fakeRBD) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix+" ") {
			n++
		}
	}
	return n
}

func (f *fakeRBD) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeRBD) reader() *Reader {
	rd := New(f, cephcmd.Squid, cephcmd.NewPace(f.clock.now, f.clock.wait))
	rd.now = f.clock.now
	return rd
}

func rbdPool(name string) cluster.Pool {
	return cluster.Pool{Name: name, Applications: []string{"rbd"}}
}

func ids(images []storage.Image) []string {
	out := make([]string, len(images))
	for i, img := range images {
		out[i] = string(img.ID)
	}
	return out
}

func TestOnlyPoolsWithTheRBDApplicationAreRead(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "vm-100-disk-0", info("vm-100-disk-0", 1<<30))
	f.add("data", "", "x", info("x", 1))
	rd := f.reader()
	pools := []cluster.Pool{rbdPool("vms"), {Name: "data", Applications: []string{"cephfs"}}, {Name: "plain"}}
	page := rd.Pools(context.Background(), pools, Query{})
	if page.Part.State != storage.StateOK || len(page.Pools) != 1 || page.Pools[0].Pool != "vms" || page.Total != 1 || len(page.Images) != 1 {
		t.Fatalf("%+v", page)
	}
	if f.count("ls") != 1 || f.count("namespace ls") != 1 {
		t.Errorf("calls %v", f.calls)
	}
	// No pool with the application, and a pool that is not one: the empty states.
	none := rd.Pools(context.Background(), []cluster.Pool{{Name: "data", Applications: []string{"cephfs"}}}, Query{})
	if none.Part.State != storage.StateNone || len(none.Images) != 0 || none.Images == nil || none.Pools == nil {
		t.Errorf("%+v", none)
	}
	other := rd.Pools(context.Background(), pools, Query{Pool: "data"})
	if other.Part.State != storage.StateNone || !strings.Contains(other.Part.Reason, `"data"`) {
		t.Errorf("%+v", other.Part)
	}
}

func TestEmptyPoolIsNoneNotAnError(t *testing.T) {
	f := newFake(t)
	f.images["vms"] = map[string]map[string]*cephcmd.RBDInfo{}
	page := f.reader().Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{})
	if page.Part.State != storage.StateNone || page.Total != 0 || page.Images == nil {
		t.Errorf("%+v", page)
	}
	// A search that finds nothing is not "no images".
	f.add("vms", "", "a", info("a", 1))
	page = f.reader().Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{Search: "zzz"})
	if page.Part.State != storage.StateOK || page.Total != 0 {
		t.Errorf("%+v", page)
	}
}

func TestNamespacesAreListedAndOneCanBeAsked(t *testing.T) {
	f := newFake(t)
	f.namespaces["k8s"] = []string{"csi", "tenant-a"}
	f.add("k8s", "", "plain", info("plain", 1))
	f.add("k8s", "csi", "csi-vol-0b0ea4f8-6a5e-11ee-9d0d-0242ac110002", info("csi-vol-0b0ea4f8-6a5e-11ee-9d0d-0242ac110002", 5))
	f.add("k8s", "tenant-a", "t", info("t", 7))
	rd := f.reader()
	page := rd.Pools(context.Background(), []cluster.Pool{rbdPool("k8s")}, Query{})
	if got := ids(page.Images); !slices.Equal(got, []string{"k8s/csi/csi-vol-0b0ea4f8-6a5e-11ee-9d0d-0242ac110002", "k8s/plain", "k8s/tenant-a/t"}) {
		t.Fatalf("%v", got)
	}
	if page.Pools[0].Namespaces != 2 || page.Pools[0].Images != 3 || page.Pools[0].Provisioned != 13 || page.Pools[0].HeadersRead != 3 {
		t.Errorf("%+v", page.Pools[0])
	}
	if page.Images[0].LooksLike != LooksKubernetesCSI {
		t.Errorf("looks like %q", page.Images[0].LooksLike)
	}
	ns := "csi"
	page = rd.Pools(context.Background(), []cluster.Pool{rbdPool("k8s")}, Query{Pool: "k8s", Namespace: &ns})
	if len(page.Images) != 1 || page.Images[0].Namespace != "csi" {
		t.Errorf("%v", ids(page.Images))
	}
	def := ""
	page = rd.Pools(context.Background(), []cluster.Pool{rbdPool("k8s")}, Query{Namespace: &def})
	if got := ids(page.Images); !slices.Equal(got, []string{"k8s/plain"}) {
		t.Errorf("the default namespace alone: %v", got)
	}
}

// 5,000 images: one rbd ls for the names, and headers only for the images of the page.
func TestFiveThousandImagesCostOneListAndTheHeadersOfAPage(t *testing.T) {
	f := newFake(t)
	for i := range 5000 {
		n := fmt.Sprintf("vm-%d-disk-0", 100+i)
		f.add("vms", "", n, info(n, 1<<30))
	}
	rd := f.reader()
	var seen []string
	cursor := ""
	pages := 0
	for {
		page := rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{Cursor: cursor, Limit: 200})
		pages++
		if page.Total != 5000 {
			t.Fatalf("total %d", page.Total)
		}
		if len(page.Images) != 200 {
			t.Fatalf("a page of %d", len(page.Images))
		}
		seen = append(seen, ids(page.Images)...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(seen) != 5000 || !sort.StringsAreSorted(seen) || len(slices.Compact(slices.Clone(seen))) != 5000 {
		t.Fatalf("pages hold %d ids, sorted %v", len(seen), sort.StringsAreSorted(seen))
	}
	if f.count("ls") != 1 {
		t.Errorf("rbd ls ran %d times, want once", f.count("ls"))
	}
	if n := f.count("info"); n > pages*roundCommands {
		t.Errorf("%d headers for %d pages: more than a round each", n, pages)
	}
	if f.count("info") == 5000 {
		t.Error("the headers of every image were read")
	}
}

// Headers come in rounds: a page of 200 is not read in one call, and the commands never pass 30 in a minute.
func TestHeadersAreReadInBoundedRoundsAtMostThirtyAMinute(t *testing.T) {
	f := newFake(t)
	for i := range 200 {
		n := fmt.Sprintf("img-%03d", i)
		f.add("vms", "", n, info(n, 1))
	}
	rd := f.reader()
	first := rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{Limit: 200})
	if first.Pending == 0 || first.Part.State != storage.StatePartial || !strings.Contains(first.Part.Reason, "not read yet") {
		t.Fatalf("the first round read it all: pending %d %+v", first.Pending, first.Part)
	}
	if n := f.count("info"); n > roundCommands {
		t.Errorf("a round ran %d headers", n)
	}
	unread := 0
	for _, img := range first.Images {
		if !img.HeaderRead {
			unread++
			if img.Used.State != storage.NotMeasured || img.Used.Why == "" || img.Features == nil {
				t.Errorf("an image without header must still be a whole record: %+v", img)
			}
		}
	}
	if unread != first.Pending {
		t.Errorf("pending %d, images without header %d", first.Pending, unread)
	}
	for range 60 {
		f.clock.advance(15 * time.Second)
		page := rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{Limit: 200})
		if page.Pending == 0 {
			break
		}
	}
	if f.count("info") < 200 {
		t.Fatalf("%d headers read", f.count("info"))
	}
	for i := range f.starts {
		n := 0
		for _, s := range f.starts[i:] {
			if s.Sub(f.starts[i]) < time.Minute {
				n++
			}
		}
		if n > cephcmd.PaceRate {
			t.Fatalf("%d commands started within a minute from command %d", n, i)
		}
	}
	if span := f.starts[len(f.starts)-1].Sub(f.starts[0]); span < 4*time.Minute {
		t.Errorf("202 commands in %s", span)
	}
}

func TestAnswersAreKeptForSixtySeconds(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1))
	rd := f.reader()
	pools := []cluster.Pool{rbdPool("vms")}
	rd.Pools(context.Background(), pools, Query{})
	n := f.total()
	f.clock.advance(59 * time.Second)
	rd.Pools(context.Background(), pools, Query{})
	if f.total() != n {
		t.Errorf("a second page within a minute ran %d more commands", f.total()-n)
	}
	f.clock.advance(2 * time.Second)
	rd.Pools(context.Background(), pools, Query{})
	if f.total() != 2*n {
		t.Errorf("after a minute the page ran %d commands, want %d", f.total()-n, n)
	}
}

func TestAFailedCommandIsNotRepeatedByTheNextPage(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1))
	f.refuse["ls vms"] = fail{13, "rbd: listing images failed: (13) Permission denied"}
	rd := f.reader()
	pools := []cluster.Pool{rbdPool("vms")}
	rd.Pools(context.Background(), pools, Query{})
	n := f.count("ls")
	rd.Pools(context.Background(), pools, Query{})
	if f.count("ls") != n {
		t.Error("a refused list was asked again at once")
	}
	f.clock.advance(FailureTTL + time.Second)
	f.refuse = map[string]fail{}
	if page := rd.Pools(context.Background(), pools, Query{}); page.Part.State != storage.StateOK || page.Total != 1 {
		t.Errorf("after the pause: %+v", page.Part)
	}
}

// The states of a part are different things: off is the plugin's, the others are the cluster's.
func TestStatesStayApart(t *testing.T) {
	pools := []cluster.Pool{rbdPool("vms")}
	for _, tc := range []struct {
		name   string
		refuse fail
		want   storage.State
		reason string
	}{
		{"denied", fail{13, "rbd: listing images failed: (13) Permission denied"}, storage.StateDenied, "cephx refused"},
		{"missing", fail{127, "bash: rbd: command not found"}, storage.StateMissing, "not on the node"},
		{"unsupported", fail{22, "rbd: unrecognised option '--all'"}, storage.StateUnsupported, "does not know"},
		{"failed", fail{1, "rbd: couldn't connect to the cluster!"}, storage.StateFailed, "rbd failed"},
		{"no answer", fail{110, "monclient: get_monmap: (110) Connection timed out"}, storage.StateFailed, "monitors did not answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.add("vms", "", "a", info("a", 1))
			f.refuse["namespace ls"] = tc.refuse
			f.refuse["ls"] = tc.refuse
			page := f.reader().Pools(context.Background(), pools, Query{})
			if page.Part.State != tc.want || !strings.Contains(page.Part.Reason, tc.reason) || len(page.Images) != 0 {
				t.Errorf("%+v", page.Part)
			}
			// Whatever rbd said on stderr stays out of the words.
			if strings.Contains(page.Part.Reason, "monclient") || strings.Contains(page.Part.Reason, "couldn't") {
				t.Errorf("stderr leaked: %q", page.Part.Reason)
			}
		})
	}
}

func TestOnePoolDeniedAndOneReadIsPartial(t *testing.T) {
	f := newFake(t)
	f.add("a", "", "x", info("x", 1))
	f.add("b", "", "y", info("y", 1))
	f.refuse["ls b"] = fail{13, "(13) Permission denied"}
	f.refuse["namespace ls b"] = fail{13, "(13) Permission denied"}
	page := f.reader().Pools(context.Background(), []cluster.Pool{rbdPool("a"), rbdPool("b")}, Query{})
	if page.Part.State != storage.StatePartial || !strings.Contains(page.Part.Reason, "pool b") || !strings.Contains(page.Part.Reason, "cephx refused") {
		t.Fatalf("%+v", page.Part)
	}
	if got := ids(page.Images); !slices.Equal(got, []string{"a/x"}) {
		t.Errorf("%v", got)
	}
	states := map[string]storage.State{}
	for _, p := range page.Pools {
		states[p.Pool] = p.Part.State
	}
	if states["a"] != storage.StateOK || states["b"] != storage.StateDenied {
		t.Errorf("pool parts %v", states)
	}
}

func TestNamesThatFailTheCheckAreCountedAndNeverRun(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "ok", info("ok", 1))
	for _, bad := range []string{"--all", "x;y", "a b", "$(id)", "é", "-x"} {
		f.add("vms", "", bad, info(bad, 1))
	}
	f.add("vms-é", "", "z", info("z", 1))
	rd := f.reader()
	page := rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms"), rbdPool("vms-é"), rbdPool("p;q")}, Query{})
	if page.Total != 7 || page.Part.State != storage.StatePartial {
		t.Fatalf("%d %+v", page.Total, page.Part)
	}
	for _, want := range []string{"6 image names are not readable by the plugin", "2 pool names are not readable"} {
		if !strings.Contains(page.Part.Reason, want) {
			t.Errorf("the reason lacks %q: %s", want, page.Part.Reason)
		}
	}
	unreadable := 0
	for _, img := range page.Images {
		if !img.Readable {
			unreadable++
			if img.HeaderRead || img.Name == "ok" {
				t.Errorf("%+v", img)
			}
		}
	}
	if unreadable != 6 {
		t.Errorf("%d unreadable images", unreadable)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, argv := range f.argvs {
		for _, a := range argv {
			if slices.Contains([]string{"--all", "x;y", "a b", "$(id)", "é", "-x", "vms-é", "p;q"}, a) && argv[7] != "snap" {
				t.Errorf("a name that fails the check was put in a command: %v", argv)
			}
		}
	}
	if len(f.argvs) != 3 {
		t.Errorf("%d commands: namespace ls, ls, and the one header", len(f.argvs))
	}
}

func TestAnImageDeletedHalfwayIsLeftOutAndTold(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1))
	f.add("vms", "", "b", nil) // listed, then gone when its header is read
	f.add("vms", "", "c", info("c", 1))
	rd := f.reader()
	pools := []cluster.Pool{rbdPool("vms")}
	page := rd.Pools(context.Background(), pools, Query{})
	if got := ids(page.Images); !slices.Equal(got, []string{"vms/a", "vms/c"}) || page.Total != 2 || page.Pools[0].Images != 2 {
		t.Fatalf("%v %d %+v", got, page.Total, page.Pools[0])
	}
	if page.Part.State != storage.StatePartial || !strings.Contains(page.Part.Reason, "1 image was deleted while they were read") {
		t.Errorf("%+v", page.Part)
	}
	// The list is still cached and still names it: the image does not come back.
	page = rd.Pools(context.Background(), pools, Query{})
	if got := ids(page.Images); !slices.Equal(got, []string{"vms/a", "vms/c"}) || page.Total != 2 {
		t.Errorf("the deleted image came back: %v", got)
	}
	// A new image of the same name is a new image once the list is read again.
	f.add("vms", "", "b", info("b", 1))
	f.clock.advance(CacheTTL + time.Second)
	page = rd.Pools(context.Background(), pools, Query{})
	if got := ids(page.Images); !slices.Equal(got, []string{"vms/a", "vms/b", "vms/c"}) {
		t.Errorf("%v", got)
	}
}

// A command that hangs ends at its time limit, the round stops (no second command meets the same wait), and the call
// says that the cluster did not answer.
func TestAHangingCommandEndsTheRound(t *testing.T) {
	f := newFake(t)
	for i := range 30 {
		f.add("vms", "", fmt.Sprintf("img-%02d", i), info("x", 1))
	}
	f.hang["namespace ls"] = true
	rd := f.reader()
	rd.cmdTimeout = 40 * time.Millisecond
	done := make(chan Page, 1)
	go func() { done <- rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{}) }()
	select {
	case page := <-done:
		if page.Part.State != storage.StateFailed || !strings.Contains(page.Part.Reason, "did not answer within its time limit") || len(page.Images) != 0 {
			t.Errorf("%+v", page.Part)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a hanging command held the call")
	}
	if f.total() != 1 {
		t.Errorf("the round went on after the hang: %v", f.calls)
	}
}

func TestAHangingCommandEndsWithTheCaller(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1))
	f.hang["namespace ls"] = true
	rd := f.reader()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	done := make(chan Page, 1)
	go func() { done <- rd.Pools(ctx, []cluster.Pool{rbdPool("vms")}, Query{}) }()
	select {
	case page := <-done:
		if page.Part.State == storage.StateOK {
			t.Errorf("%+v", page.Part)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call outlived its caller")
	}
	// The caller's end is not cached as an answer of the cluster.
	f.hang = map[string]bool{}
	if page := rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{}); page.Part.State != storage.StateOK || len(page.Images) != 1 {
		t.Errorf("%+v", page.Part)
	}
}

func TestSearchAndCursor(t *testing.T) {
	f := newFake(t)
	for _, n := range []string{"vm-100-disk-0", "vm-101-disk-0", "base-9000-disk-0"} {
		f.add("vms", "", n, info(n, 1))
	}
	rd := f.reader()
	pools := []cluster.Pool{rbdPool("vms")}
	page := rd.Pools(context.Background(), pools, Query{Search: "VM-10"})
	if got := ids(page.Images); !slices.Equal(got, []string{"vms/vm-100-disk-0", "vms/vm-101-disk-0"}) || page.Total != 2 {
		t.Errorf("%v", got)
	}
	page = rd.Pools(context.Background(), pools, Query{Limit: 1})
	if len(page.Images) != 1 || page.NextCursor != "vms/base-9000-disk-0" || page.Total != 3 {
		t.Fatalf("%+v", page)
	}
	page = rd.Pools(context.Background(), pools, Query{Limit: 1, Cursor: page.NextCursor})
	if got := ids(page.Images); !slices.Equal(got, []string{"vms/vm-100-disk-0"}) {
		t.Errorf("%v", got)
	}
	page = rd.Pools(context.Background(), pools, Query{Cursor: "vms/vm-101-disk-0"})
	if len(page.Images) != 0 || page.NextCursor != "" {
		t.Errorf("past the end: %+v", page)
	}
}

func TestTrashAndMirroringAreReadOnlyForAPoolThatIsAsked(t *testing.T) {
	f := newFake(t)
	i := info("a", 1, "journaling")
	i.Mirroring = &cephcmd.RBDMirroring{Mode: "journal", State: "enabled", Primary: true}
	f.add("vms", "", "a", i)
	f.add("vms", "", "b", info("b", 1))
	f.trash["vms/"] = []cephcmd.RBDTrash{
		{ID: "t1", Name: "gone", Source: "USER", DeletedAt: "Mon Dec 28 11:00:00 2026", Status: "protected until Wed Dec 30 11:00:00 2026"},
		{ID: "t2", Name: "old", Source: "USER_PARENT", Status: "expired at Sun Dec 27 11:00:00 2026"},
	}
	f.mirror["vms/"] = cephcmd.RBDMirrorStatus{Summary: cephcmd.RBDMirrorSummary{Health: "WARNING"}}
	rd := f.reader()
	pools := []cluster.Pool{rbdPool("vms")}
	all := rd.Pools(context.Background(), pools, Query{})
	// Not read is not zero: the all-pools page says that it did not read the trash or the mirroring.
	if f.count("trash ls --all --long") != 0 || f.count("mirror pool status") != 0 || all.Pools[0].TrashRead || all.Pools[0].MirroringRead || all.Pools[0].TrashList == nil {
		t.Errorf("the all-pools page read trash or mirroring: %v", f.calls)
	}
	one := rd.Pools(context.Background(), pools, Query{Pool: "vms"})
	p := one.Pools[0]
	if !p.TrashRead || !p.MirroringRead || p.Trash != 2 || p.TrashList[0].Source != "user" || p.TrashList[0].ExpiresAt != "Wed Dec 30 11:00:00 2026" || p.TrashList[1].ExpiresAt != "" || p.TrashList[1].Source != "user_parent" {
		t.Errorf("trash %+v", p.TrashList)
	}
	if p.Mirroring != "WARNING" || f.count("mirror pool status") != 1 {
		t.Errorf("mirroring %q %v", p.Mirroring, f.calls)
	}
	if one.Images[0].Mirroring == nil || !one.Images[0].Mirroring.Primary {
		t.Errorf("%+v", one.Images[0].Mirroring)
	}
}

func TestNoMirrorStatusWithoutAMirroredImage(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1))
	f.reader().Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{Pool: "vms"})
	if f.count("mirror pool status") != 0 {
		t.Error("rbd mirror pool status ran for a pool without a mirrored image")
	}
}

func openRef(t *testing.T, pool, ns, name string) cephcmd.ImageRef {
	t.Helper()
	p, err := cephcmd.NewPoolRef(pool, ns)
	if err != nil {
		t.Fatal(err)
	}
	r, err := cephcmd.NewImageRef(p, name)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOpenedImageHasSnapshotsChildrenWatchersAndUsedBytes(t *testing.T) {
	f := newFake(t)
	name := "vm-100-disk-0"
	i := info(name, 32<<30, fastDiff()...)
	i.SnapshotCount = 3
	i.Parent = &cephcmd.RBDParent{Pool: "vms", Image: "base-9000-disk-0", Snapshot: "__base__"}
	i.Mirroring = &cephcmd.RBDMirroring{Mode: "snapshot", State: "enabled"}
	f.add("vms", "", name, i)
	key := "vms//" + name
	f.snaps[key] = []cephcmd.RBDSnap{
		{ID: 4, Name: "pre", Size: 32 << 30, Protected: "true", Timestamp: "Mon Dec 28 09:00:00 2026", Namespace: cephcmd.RBDSnapNamespace{Type: "user"}},
		{ID: 9, Name: "nightly", Size: 32 << 30, Protected: "false", Timestamp: "Tue Dec 29 01:00:00 2026", Namespace: cephcmd.RBDSnapNamespace{Type: "user"}},
		{ID: 11, Name: ".mirror.x", Size: 32 << 30, Namespace: cephcmd.RBDSnapNamespace{Type: "mirror"}},
	}
	f.children[key] = []cephcmd.RBDChild{{Pool: "vms", Image: "vm-101-disk-0"}, {Pool: "k8s", Namespace: "csi", Image: "c1", Trash: true}, {ID: "dead", Trash: true}}
	f.watchers[key] = []cephcmd.RBDWatcher{{Address: "192.0.2.11:0/1", Client: 4182, Cookie: 7}}
	f.du[key] = cephcmd.RBDDu{Images: []cephcmd.RBDDuImage{
		{Name: name, Snapshot: "pre", SnapshotID: 4, Used: 8 << 30}, {Name: name, Snapshot: "nightly", SnapshotID: 9, Used: 1 << 30}, {Name: name, Used: 2 << 30},
	}}
	rd := f.reader()
	o, err := rd.Image(context.Background(), openRef(t, "vms", "", name), false)
	if err != nil {
		t.Fatal(err)
	}
	img := o.Image
	if !img.HeaderRead || img.Size != 32<<30 || img.Snapshots != 3 || img.Parent == nil || img.Parent.ID != "vms/base-9000-disk-0" || img.Mirroring == nil || img.Mirroring.Mode != "snapshot" {
		t.Errorf("header %+v", img)
	}
	if img.LooksLike != LooksProxmoxVMDisk || img.Guest != 100 {
		t.Errorf("looks like %q %d", img.LooksLike, img.Guest)
	}
	if len(img.SnapshotList) != 3 || !img.SnapshotList[0].Protected || img.SnapshotList[0].Kind != "user" || img.SnapshotList[2].Kind != "mirror" || img.NewestSnapshot != "Tue Dec 29 01:00:00 2026" {
		t.Errorf("snapshots %+v newest %q", img.SnapshotList, img.NewestSnapshot)
	}
	if img.SnapshotList[0].Used != (storage.Measure{State: storage.Measured, Bytes: 8 << 30}) || img.SnapshotList[2].Used.State != storage.NotMeasured {
		t.Errorf("snapshot use %+v", img.SnapshotList)
	}
	if img.Used.State != storage.Measured || img.Used.Bytes != 11<<30 {
		t.Errorf("used %+v", img.Used)
	}
	if !img.ChildrenRead || len(img.Children) != 2 || !img.Children[1].Trash || img.Children[1].ID != "k8s/csi/c1" || o.Children.State != storage.StatePartial {
		t.Errorf("children %+v %+v", img.Children, o.Children)
	}
	if !img.WatchersRead || len(img.Watchers) != 1 || img.Watchers[0].Client != "client.4182" || img.Watchers[0].Address != "" {
		t.Errorf("the address of a watcher without sensitive: %+v", img.Watchers)
	}
	for name, p := range map[string]storage.Part{"snapshots": o.Snapshots, "watchers": o.Watchers, "used": o.Used} {
		if p.State != storage.StateOK {
			t.Errorf("%s: %+v", name, p)
		}
	}
	b, _ := json.Marshal(o)
	if strings.Contains(string(b), "192.0.2") {
		t.Errorf("an address in the record: %s", b)
	}
	sens, err := rd.Image(context.Background(), openRef(t, "vms", "", name), true)
	if err != nil || sens.Image.Watchers[0].Address != "192.0.2.11:0/1" {
		t.Errorf("sensitive: %+v %v", sens.Image.Watchers, err)
	}
	// Opened a second time: from the cache, and the address of the first read is not kept in what was served before.
	before := f.total()
	if _, err := rd.Image(context.Background(), openRef(t, "vms", "", name), false); err != nil || f.total() != before {
		t.Errorf("a second open ran %d commands, %v", f.total()-before, err)
	}
}

// Without a valid fast-diff rbd du reads every object of the image: it is never run.
func TestDuIsNeverRunWithoutAValidFastDiff(t *testing.T) {
	for name, tc := range map[string]struct {
		features, flags []string
		why             string
	}{
		"no fast-diff": {[]string{"layering", "exclusive-lock"}, nil, "fast-diff is off"},
		"no map":       {[]string{"layering", "fast-diff"}, nil, "fast-diff is off"},
		"invalid":      {fastDiff(), []string{"fast diff invalid"}, "flagged invalid"},
		"map invalid":  {fastDiff(), []string{"object map invalid"}, "flagged invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t) // a du call fails the test
			i := info("a", 1<<30, tc.features...)
			i.Flags = tc.flags
			f.add("vms", "", "a", i)
			f.snaps["vms//a"] = []cephcmd.RBDSnap{{ID: 1, Name: "s", Protected: "false", Namespace: cephcmd.RBDSnapNamespace{Type: "user"}}}
			o, err := f.reader().Image(context.Background(), openRef(t, "vms", "", "a"), false)
			if err != nil {
				t.Fatal(err)
			}
			if f.count("du") != 0 || o.Image.Used.State != storage.NotMeasured || !strings.Contains(o.Image.Used.Why, tc.why) || o.Image.SnapshotList[0].Used.State != storage.NotMeasured {
				t.Errorf("%+v %v", o.Image.Used, f.calls)
			}
			if o.Used.State != storage.StateOK || !strings.Contains(o.Used.Reason, tc.why) {
				t.Errorf("part %+v", o.Used)
			}
		})
	}
}

// A part that cannot be read does not take the others with it, and says why.
func TestOnePartDeniedTheOthersStay(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1<<30, fastDiff()...))
	f.du["vms//a"] = cephcmd.RBDDu{Images: []cephcmd.RBDDuImage{{Name: "a", Used: 5}}}
	f.refuse["status vms"] = fail{13, "rbd: error: (13) Permission denied"}
	o, err := f.reader().Image(context.Background(), openRef(t, "vms", "", "a"), true)
	if err != nil {
		t.Fatal(err)
	}
	if o.Watchers.State != storage.StateDenied || !strings.Contains(o.Watchers.Reason, "watchers of vms/a") || o.Image.WatchersRead {
		t.Errorf("watchers %+v", o.Watchers)
	}
	if o.Snapshots.State != storage.StateOK || o.Children.State != storage.StateOK || o.Used.State != storage.StateOK || o.Image.Used.Bytes != 5 {
		t.Errorf("the other parts: %+v", o)
	}
	if o.Image.Watchers == nil || o.Image.Children == nil || o.Image.SnapshotList == nil {
		t.Error("a list of the record is null")
	}
}

func TestOpeningADeletedImageIsNotFoundAndTheListsForgetIt(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1))
	f.add("vms", "", "b", nil)
	rd := f.reader()
	_, err := rd.Image(context.Background(), openRef(t, "vms", "", "b"), false)
	if cephcmd.KindOf(err) != cephcmd.KindNotFound {
		t.Fatalf("%v", err)
	}
	page := rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{})
	if got := ids(page.Images); !slices.Equal(got, []string{"vms/a"}) {
		t.Errorf("%v", got)
	}
}

func TestOpeningAnImageWhenTheToolIsMissingOrDenied(t *testing.T) {
	for name, tc := range map[string]struct {
		refuse fail
		kind   cephcmd.Kind
	}{
		"missing": {fail{127, "rbd: command not found"}, cephcmd.KindMissing},
		"denied":  {fail{13, "(13) Permission denied"}, cephcmd.KindDenied},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.add("vms", "", "a", info("a", 1))
			f.refuse["info"] = tc.refuse
			_, err := f.reader().Image(context.Background(), openRef(t, "vms", "", "a"), false)
			if cephcmd.KindOf(err) != tc.kind {
				t.Errorf("%v", err)
			}
		})
	}
}

func TestLooksLike(t *testing.T) {
	for name, want := range map[string]struct {
		kind  string
		guest int
	}{
		"vm-100-disk-0":       {LooksProxmoxVMDisk, 100},
		"vm-123456-disk-12":   {LooksProxmoxVMDisk, 123456},
		"vm-100-cloudinit":    {LooksProxmoxVMDisk, 100},
		"vm-100-state-before": {LooksProxmoxVMDisk, 100},
		"base-9000-disk-0":    {LooksProxmoxTemplateDisk, 9000},
		"vm-99-disk-0":        {"", 0},
		"vm-100-disk-":        {"", 0},
		"xvm-100-disk-0":      {"", 0},
		"vm-100-disk-0-extra": {"", 0},
		"csi-vol-0b0ea4f8-6a5e-11ee-9d0d-0242ac110002":  {LooksKubernetesCSI, 0},
		"csi-snap-0b0ea4f8-6a5e-11ee-9d0d-0242ac110002": {LooksKubernetesCSI, 0},
		"csi-vol-xyz": {"", 0},
		"my-backup":   {"", 0},
		"":            {"", 0},
	} {
		if kind, guest := LooksLike(name); kind != want.kind || guest != want.guest {
			t.Errorf("%q: %q %d, want %q %d", name, kind, guest, want.kind, want.guest)
		}
	}
}

// Pages and opened images at the same time: one command at a time, no data race.
func TestConcurrentReadsRunOneCommandAtATime(t *testing.T) {
	f := newFake(t)
	for i := range 40 {
		n := fmt.Sprintf("img-%02d", i)
		f.add("vms", "", n, info(n, 1))
	}
	var running, overlap int
	var mu sync.Mutex
	rd := f.reader()
	inner := rd.runner
	rd.runner = guard{inner, &mu, &running, &overlap}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			if g%2 == 0 {
				rd.Pools(ctx, []cluster.Pool{rbdPool("vms")}, Query{Limit: 20})
			} else if _, err := rd.Image(ctx, openRef(t, "vms", "", fmt.Sprintf("img-%02d", g)), g%4 == 1); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if overlap != 0 {
		t.Errorf("%d commands ran at the same time as another", overlap)
	}
	// The same key asked at the same time ran once.
	if n := f.count("ls"); n != 1 {
		t.Errorf("rbd ls ran %d times", n)
	}
}

type guard struct {
	cephcmd.Runner
	mu               *sync.Mutex
	running, overlap *int
}

func (g guard) Run(ctx context.Context, v cephcmd.Vector, l cephcmd.Limits) (cephcmd.Output, error) {
	g.mu.Lock()
	*g.running++
	if *g.running > 1 {
		*g.overlap++
	}
	g.mu.Unlock()
	defer func() { g.mu.Lock(); *g.running--; g.mu.Unlock() }()
	return g.Runner.Run(ctx, v, l)
}

// Close ends a command that hangs, so that a connection that stops does not wait for the time limit of rbd.
func TestCloseEndsAHangingCommand(t *testing.T) {
	f := newFake(t)
	f.add("vms", "", "a", info("a", 1))
	f.hang["namespace ls"] = true
	rd := f.reader()
	done := make(chan Page, 1)
	go func() { done <- rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{}) }()
	for f.total() == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := rd.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case page := <-done:
		if page.Part.State == storage.StateOK {
			t.Errorf("%+v", page.Part)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end the command")
	}
	if _, err := rd.Image(context.Background(), openRef(t, "vms", "", "a"), false); err == nil {
		t.Error("a closed reader read an image")
	}
}

// Two names that the plugin does not put in a command stay two images: each has an id of its own, made from its raw
// name, whatever their shown forms look like.
func TestUnreadableNamesStayApart(t *testing.T) {
	f := newFake(t)
	f.images["vms"] = map[string]map[string]*cephcmd.RBDInfo{"": {"vm\x07": nil, `vm\u{0007}`: nil, "ok": info("ok", 1<<30)}}
	page := f.reader().Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{})
	seen := map[storage.ImageID]bool{}
	for _, img := range page.Images {
		if seen[img.ID] {
			t.Errorf("two images share the id %q", img.ID)
		}
		seen[img.ID] = true
		if !img.Readable && !strings.HasPrefix(string(img.ID), "unreadable:") {
			t.Errorf("an unreadable name has the id %q", img.ID)
		}
	}
	if len(page.Images) != 3 || page.Total != 3 {
		t.Fatalf("%d images of %d", len(page.Images), page.Total)
	}
}

// An image listed under an unreadable: id is found gone when a later list of its pool no longer names it.
func TestAnUnreadableImageIsFoundGone(t *testing.T) {
	f := newFake(t)
	f.images["vms"] = map[string]map[string]*cephcmd.RBDInfo{"": {"vm\x07": nil, "ok": info("ok", 1<<30)}}
	rd := f.reader()
	var id storage.ImageID
	for _, img := range rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{}).Images {
		if !img.Readable {
			id = img.ID
		}
	}
	if id == "" {
		t.Fatal("no unreadable image")
	}
	if gone := rd.Gone([]storage.ImageID{id}); len(gone) != 0 {
		t.Fatalf("listed, yet gone: %v", gone)
	}
	delete(f.images["vms"][""], "vm\x07")
	f.clock.advance(time.Hour)
	rd.Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{})
	if gone := rd.Gone([]storage.ImageID{id}); len(gone) != 1 {
		t.Fatalf("deleted, yet kept: %v", gone)
	}
}

// A pool that refuses its namespaces and its names is one refusal, said once.
func TestARefusedPoolIsSaidOnce(t *testing.T) {
	f := newFake(t)
	f.images["vms"] = map[string]map[string]*cephcmd.RBDInfo{"": {"a": info("a", 1<<30)}}
	f.refuse["namespace ls vms"] = fail{13, "rbd: (13) Permission denied"}
	f.refuse["ls vms"] = fail{13, "rbd: listing images failed: (13) Permission denied"}
	page := f.reader().Pools(context.Background(), []cluster.Pool{rbdPool("vms")}, Query{})
	all := page.Part.Reason
	for _, p := range page.Pools {
		all += " " + p.Part.Reason
	}
	t.Logf("%s", all)
	if n := strings.Count(page.Part.Reason, "cephx refused"); n != 1 {
		t.Errorf("said %d times: %s", n, page.Part.Reason)
	}
}
