package cephcmd

import (
	"slices"
	"strings"
	"testing"
)

// toolAllowlist is the complete, reviewed set of tool commands. Adding one requires adding it here; every entry only
// reads and none prints a key.
var toolAllowlist = []string{
	"rbd namespace ls",
	"rbd ls",
	"rbd info",
	"rbd snap ls --all",
	"rbd children --all",
	"rbd status",
	"rbd trash ls --all --long",
	"rbd du",
	"rbd mirror pool status",
	"radosgw-admin realm list",
	"radosgw-admin zonegroup list",
	"radosgw-admin zone list",
	"radosgw-admin bucket list",
	"radosgw-admin bucket stats",
	"radosgw-admin bucket limit check",
	"radosgw-admin reshard list",
	"radosgw-admin user list",
	"radosgw-admin user stats",
	"radosgw-admin metadata get",
	"radosgw-admin policy",
	"radosgw-admin --version",
}

// toolForbidden are words no tool entry holds: writes, and every command that prints or changes a key.
var toolForbidden = []string{"create", "rm", "remove", "delete", "purge", "modify", "set", "enable", "disable", "rename",
	"link", "unlink", "sync", "trim", "flatten", "resize", "lock", "clone", "protect", "unprotect", "rollback", "promote",
	"demote", "resync", "peer", "bootstrap", "import", "export", "map", "unmap", "device", "feature", "config", "key",
	"keys", "caps", "subuser", "role", "info-user", "--sync-stats", "--fix", "--check-objects", "-l", "--long-format",
	"restore", "move", "mv", "cp", "copy", "write", "bench", "check-objects", "--secret", "--secret-key", "--access-key", "--gen-secret", "--gen-access-key"}

func TestToolTableMatchesAllowlist(t *testing.T) {
	var got []string
	for _, s := range ToolTable() {
		words := append(append([]string{string(s.Program)}, s.Prefix...), s.Args...)
		got = append(got, string(s.Name))
		if string(s.Name) != strings.Join(words, " ") {
			t.Errorf("name %q differs from program, prefix and arguments %q", s.Name, words)
		}
		for _, w := range words {
			if slices.Contains(toolForbidden, w) {
				t.Errorf("%q holds the forbidden word %q", s.Name, w)
			}
		}
		if s.Program == ProgramRGW && slices.Equal(s.Prefix, []string{"user", "info"}) {
			t.Errorf("%q prints S3 keys", s.Name)
		}
		if s.MaxBytes <= 0 || s.Timeout <= 0 || s.MinRelease < OldestSupported || s.Service != "" || s.Change || !slices.Contains(Programs, s.Program) {
			t.Errorf("%q: limits or kind not right: %+v", s.Name, s)
		}
		if _, ok := Lookup(s.Name); ok {
			t.Errorf("%q is also in the ceph read table", s.Name)
		}
	}
	if !slices.Equal(got, toolAllowlist) {
		t.Fatalf("tool table differs from the allowlist:\n got %v\nwant %v", got, toolAllowlist)
	}
}

func allToolCommands(t *testing.T) []AnyCommand {
	t.Helper()
	pool, err := NewPoolRef("rbd", "")
	must(t, err)
	ns, err := NewPoolRef("rbd", "k8s")
	must(t, err)
	img, err := NewImageRef(ns, "vm-100-disk-0")
	must(t, err)
	b, err := NewBucketRef("acme", "photos")
	must(t, err)
	u, err := NewUserRef("", "alice")
	must(t, err)
	var out []AnyCommand
	add := func(c AnyCommand, err error) {
		t.Helper()
		must(t, err)
		out = append(out, c)
	}
	add(RBDNamespaceLs("rbd"))
	add(RBDLs(pool))
	add(RBDLs(ns))
	add(RBDInfoOf(img))
	add(RBDSnapLs(img))
	add(RBDChildren(img))
	add(RBDStatusOf(img))
	add(RBDTrashLs(pool))
	add(RBDDuOf(img, &RBDInfo{Features: []string{"layering", "exclusive-lock", "object-map", "fast-diff"}}))
	add(RBDMirrorPoolStatus(pool))
	out = append(out, RGWRealmList(), RGWZonegroupList(), RGWZoneList(), RGWBucketList(), RGWBucketLimitCheck(), RGWReshardList(), RGWUserList(), RGWVersion())
	add(RGWBucketStatsOf(b))
	add(RGWUserStatsOf(u))
	add(RGWBucketInstanceOf(b, "8c3e2a.4127.1"))
	add(RGWBucketPolicyOf(b))
	return out
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestToolArgvShape(t *testing.T) {
	covered := map[Name]bool{}
	for _, c := range allToolCommands(t) {
		covered[c.Name()] = true
		argv, s := c.Argv().Words(), c.Spec()
		if !slices.Equal(argv[:len(s.Head())], s.Head()) || argv[0] != string(s.Program) {
			t.Errorf("%s: argv %v does not start with the program and the head", c.Name(), argv)
		}
		if n := len(argv); argv[n-2] != "--format" || argv[n-1] != "json" {
			t.Errorf("%s: argv %v does not end with --format json", c.Name(), argv)
		}
		for _, a := range argv {
			if a == "" || strings.ContainsAny(a, " \t\n\"'`$;|&<>()\\*?") {
				t.Errorf("%s: %q is not a plain token", c.Name(), a)
			}
		}
	}
	for _, s := range ToolTable() {
		if !covered[s.Name] {
			t.Errorf("no constructor exercised for %q", s.Name)
		}
	}
	img, _ := NewImageRef(PoolRef{Pool: "rbd", Namespace: "k8s"}, "csi-vol-1")
	c, _ := RBDInfoOf(img)
	want := "rbd --client_mount_timeout 15 --rados_mon_op_timeout 15 --rados_osd_op_timeout 25 info --pool rbd --namespace k8s --image csi-vol-1 --format json"
	if got := strings.Join(c.Argv().Words(), " "); got != want {
		t.Errorf("rbd info argv\n got %s\nwant %s", got, want)
	}
	ls, _ := RBDLs(PoolRef{Pool: "rbd"})
	if got := strings.Join(ls.Argv().Words(), " "); strings.Contains(got, "--namespace") || strings.Contains(got, " -l") {
		t.Errorf("rbd ls argv %s", got)
	}
	for _, b := range []BucketRef{{Tenant: "acme", Bucket: "photos"}, {Bucket: "photos"}} {
		want := map[string]string{"acme": "--bucket acme/photos --format json", "": "--bucket photos --format json"}[b.Tenant]
		st, _ := RGWBucketStatsOf(b)
		pol, _ := RGWBucketPolicyOf(b)
		for _, c := range []AnyCommand{st, pol} {
			if got := strings.Join(c.Argv().Words(), " "); !strings.HasSuffix(got, want) || strings.Contains(got, "--tenant") {
				t.Errorf("%s argv %s: radosgw-admin refuses --tenant without --uid", c.Name(), got)
			}
		}
	}
	inst, _ := RGWBucketInstanceOf(BucketRef{Tenant: "acme", Bucket: "photos"}, "abc.1")
	if a := inst.Argv().Words(); a[len(a)-3] != "bucket.instance:acme/photos:abc.1" || a[len(a)-4] != "get" {
		t.Errorf("metadata get argv %v", a)
	}
}

func TestToolConstructorsRejectBadNames(t *testing.T) {
	bad := []string{"", "-x", "--pool", "a b", "a;b", "a/b", "a@b", "x\n", "$(id)", "`id`", "a'b", "..", strings.Repeat("a", 300), "é"}
	for _, n := range bad {
		if _, err := NewPoolRef(n, ""); err == nil && n != ".." {
			t.Errorf("pool %q accepted", n)
		}
		if _, err := NewPoolRef("rbd", n); err == nil && n != "" {
			t.Errorf("namespace %q accepted", n)
		}
		if _, err := NewImageRef(PoolRef{Pool: "rbd"}, n); err == nil {
			t.Errorf("image %q accepted", n)
		}
		if _, err := NewBucketRef("", n); err == nil {
			t.Errorf("bucket %q accepted", n)
		}
		if _, err := NewUserRef("", n); err == nil && n != "a@b" {
			t.Errorf("user %q accepted", n)
		}
		if _, err := NewUserRef(n, "alice"); err == nil && n != "" {
			t.Errorf("tenant %q accepted", n)
		}
		if _, err := RBDNamespaceLs(n); err == nil && n != ".." {
			t.Errorf("namespace ls of pool %q accepted", n)
		}
		if _, err := RGWBucketInstanceOf(BucketRef{Bucket: "photos"}, n); err == nil {
			t.Errorf("bucket instance id %q accepted", n)
		}
	}
	// A ref built by hand, past the constructor, is checked again.
	if _, err := RBDInfoOf(ImageRef{PoolRef: PoolRef{Pool: "rbd"}, Image: "--all"}); err == nil {
		t.Error("an image name that is an option was accepted")
	}
	if _, err := RGWUserStatsOf(UserRef{ID: "a$b"}); err == nil {
		t.Error("a user id with $ was accepted")
	}
}

// rbd du without fast-diff reads every object of the image: the constructor refuses it.
func TestDuOnlyWithFastDiff(t *testing.T) {
	img, _ := NewImageRef(PoolRef{Pool: "rbd"}, "vm-1-disk-0")
	for name, info := range map[string]*RBDInfo{
		"no info":      nil,
		"no fast-diff": {Features: []string{"layering", "object-map"}},
		"no map":       {Features: []string{"fast-diff"}},
		"invalid":      {Features: []string{"object-map", "fast-diff"}, Flags: []string{"fast diff invalid"}},
		"map invalid":  {Features: []string{"object-map", "fast-diff"}, Flags: []string{"object map invalid"}},
	} {
		if _, err := RBDDuOf(img, info); err == nil {
			t.Errorf("%s: du accepted", name)
		}
	}
}

func TestToolCapabilities(t *testing.T) {
	for _, p := range Programs {
		for _, users := range []bool{false, true} {
			for _, r := range []Release{Reef, Squid, Tentacle, 21} {
				mon, osd := ToolCapabilities(p, []string{"rbd", "vms"}, users, r)
				// The write-mode rights of radosgw-admin's start, exactly, and only those of its release.
				want := map[Release]string{Tentacle: RGWDataLogWatch("rbd")}[r]
				if p == ProgramRGW && want != "" {
					if strings.Count(osd, want) != 1 {
						t.Errorf("%s: rgw caps without %q: %s", r, want, osd)
					}
					osd = strings.Replace(osd, want, "", 1)
				}
				if strings.Contains(osd, "data_loggenerations") || strings.Contains(osd, "rgw.control") {
					t.Errorf("%s %s caps hold a right of another release: %s", p, r, osd)
				}
				for _, caps := range []string{mon, osd} {
					for _, bad := range []string{"allow *", "allow rw", "allow w", " w ", "x ", "auth", "config-key", "allow r,", "blocklist", "profile rbd ", "profile rbd,"} {
						if strings.Contains(caps+",", bad) {
							t.Errorf("%s caps hold %q: %s", p, bad, caps)
						}
					}
				}
				if mon == "allow r" || !strings.HasPrefix(mon, "allow service mon r") {
					t.Errorf("%s mon caps %s", p, mon)
				}
			}
		}
	}
	_, osd := ToolCapabilities(ProgramRGW, []string{"default"}, false, Squid)
	if strings.Contains(osd, "users.uid") || !strings.Contains(osd, "rgw.meta namespace=root") {
		t.Errorf("rgw osd caps without users read the user records: %s", osd)
	}
	_, osd = ToolCapabilities(ProgramRGW, []string{"default"}, true, Squid)
	if !strings.Contains(osd, "namespace=users.uid") || strings.Contains(osd, "users.keys") {
		t.Errorf("rgw osd caps with users %s", osd)
	}
}

func TestClassifyTool(t *testing.T) {
	for stderr, want := range map[string]Kind{
		"bash: line 1: rbd: command not found":                                     KindMissing,
		"rbd: error opening pool 'x': (1) Operation not permitted":                 KindDenied,
		"rbd: listing images failed: (13) Permission denied":                       KindDenied,
		"rbd: error opening image foo: (2) No such file or directory":              KindNotFound,
		"rbd: couldn't connect to the cluster!":                                    KindFailed,
		"failed to fetch mon config (--no-mon-config to skip)":                     KindFailed,
		"2026-12-29T10:00:00 7f monclient: get_monmap: (110) Connection timed out": KindUnavailable,
		"could not init bucket: (2) No such file or directory":                     KindNotFound,
		// radosgw-admin 20.2 on a removed bucket: ERR_NO_SUCH_BUCKET (measured in the sandbox).
		"failure: (2002) Unknown error 2002":                        KindNotFound,
		"rbd: unrecognised option '--all'":                          KindUnsupported,
		"ERROR: failed to initialize watch: (13) Permission denied": KindDenied,
		// Real stderr of radosgw-admin 20.2.5 for user list with the buckets-only right (exit 5).
		"ERROR: lists_keys_next(): (5) Input/output error\n2026-12-30T00:44:25.167+0000 7b27 1 rgw_list_pool: Failed to begin iteration of pool default.rgw.meta with error rados_nobjects_list_next2: Operation not permitted": KindDenied,
		// Real stderr of rbd 20.2.5 on Proxmox VE when the keyring is not where ceph.conf names it (exit 2).
		"monclient: Key loading failed with: unable to find a keyring via 'keyring' config /etc/pve/priv/ceph.client.x.keyring: (2) No such file or directory\nrbd: couldn't connect to the cluster!": KindDenied,
	} {
		if got := classifyTool(1, []byte(stderr)); got != want {
			t.Errorf("%q: %s, want %s", stderr, got, want)
		}
	}
	if classifyTool(127, nil) != KindMissing {
		t.Error("exit 127 is not a missing program")
	}
	e := &Error{Command: CmdRBDLs, Kind: KindDenied}
	if e.Error() != "rbd ls: denied" {
		t.Errorf("error text %q", e.Error())
	}
}

func TestToolDecodersRefuseNull(t *testing.T) {
	for _, c := range allToolCommands(t) {
		if _, err := c.DecodeAny([]byte("null")); err == nil {
			t.Errorf("%s: null decoded", c.Name())
		}
		if _, err := c.DecodeAny([]byte("{} []")); err == nil {
			t.Errorf("%s: trailing data decoded", c.Name())
		}
	}
	inst, _ := RGWBucketInstanceOf(BucketRef{Bucket: "photos"}, "abc.1")
	v, err := inst.Decode([]byte(`{"key":"bucket.instance:photos:abc.1","data":{"bucket_info":{"flags":34},"attrs":[{"key":"user.rgw.acl","val":"AAA="},{"key":"user.rgw.iam-policy","val":"e30="},{"key":"user.rgw.x-amz-secret","val":"c2VjcmV0"}]}}`))
	if err != nil || v.Flags != 34 || len(v.Attrs) != 1 || v.Attrs[0].Key != "user.rgw.iam-policy" {
		t.Errorf("bucket instance %+v %v", v, err)
	}
}

// radosgw-admin starts without its cache in every release, and without restore shards from Ceph 20 on: an older
// release refuses the unknown flag (EINVAL), so it never gets it. rbd gets neither.
func TestRGWVectorOfEachRelease(t *testing.T) {
	for _, tc := range []struct {
		r       Release
		restore bool
	}{{Reef, false}, {Squid, false}, {Tentacle, true}} {
		argv := RGWBucketList().ArgvFor(tc.r).Words()
		joined := strings.Join(argv, " ")
		if !strings.Contains(joined, " --rgw_cache_enabled false ") {
			t.Errorf("%s: %s", tc.r, joined)
		}
		if strings.Contains(joined, "--rgw_restore_max_objs 0") != tc.restore {
			t.Errorf("%s: restore shards: %s", tc.r, joined)
		}
		if argv[0] != string(ProgramRGW) || !strings.HasSuffix(joined, "bucket list --format json") {
			t.Errorf("%s: %s", tc.r, joined)
		}
	}
	ls, _ := RBDLs(PoolRef{Pool: "rbd"})
	if strings.Contains(strings.Join(ls.ArgvFor(Tentacle).Words(), " "), "--rgw") {
		t.Error("rbd gets gateway options")
	}
}

// The version line of each release, as the real programs print it.
func TestRGWVersionDecodes(t *testing.T) {
	for line, want := range map[string]Release{
		"ceph version 20.2.6 (93037348b1a1afd7601232d52dd4748e7f9c75f5) tentacle (stable - RelWithDebInfo)\n": Tentacle,
		"ceph version 19.2.9 (65b567d2453d803b0dbbb0dd3cfff03e273721b2) squid (stable)":                       Squid,
		"ceph version 18.2.8 (efac5a54607c13fa50d4822e50242b86e6e446df) reef (stable)":                        Reef,
	} {
		v, err := RGWVersion().Decode([]byte(line))
		if err != nil || v.Major != want {
			t.Errorf("%q: %+v %v", line, v, err)
		}
	}
	for _, bad := range []string{"", "radosgw-admin: command not found", "{}", "ceph version x.y"} {
		if _, err := RGWVersion().Decode([]byte(bad)); err == nil {
			t.Errorf("%q decoded", bad)
		}
	}
}
