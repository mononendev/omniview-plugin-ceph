package sshrunner

import (
	"slices"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// sampleOf is a value of each kind of option, as the constructors would write it.
var sampleOf = map[cephcmd.ParamKind]string{
	cephcmd.ParamPool: "vms", cephcmd.ParamNamespace: "ns1", cephcmd.ParamImage: "vm-100-disk-0", cephcmd.ParamBucketKey: "acme/photos",
	cephcmd.ParamTenant: "acme", cephcmd.ParamUID: "alice", cephcmd.ParamInstance: "bucket.instance:acme/photos:abc.123.1",
}

// toolVectors are the vectors of every entry of the tool table, for every release, with every option.
func toolVectors(t *testing.T) [][]string {
	var out [][]string
	for _, s := range cephcmd.ToolTable() {
		for _, r := range []cephcmd.Release{0, cephcmd.Reef, cephcmd.Squid, cephcmd.Tentacle, cephcmd.Tentacle + 1} {
			v := s.HeadFor(r)
			for _, o := range s.Options {
				val := sampleOf[o.Kind]
				if !cephcmd.ValidParam(o.Kind, val) {
					t.Fatalf("the sample %q is no %s", val, o.Kind)
				}
				if !o.Positional {
					v = append(v, o.Flag)
				}
				v = append(v, val)
			}
			out = append(out, append(v, "--format", "json"))
		}
	}
	return out
}

// Every vector of the tool table has the runner's own closed form.
func TestToolFormTakesTheTable(t *testing.T) {
	for _, v := range toolVectors(t) {
		if !closedToolForm(v) {
			t.Errorf("the closed form refuses %q", v)
		}
		if _, ok := toolVector(v); !ok {
			t.Errorf("the runner refuses %q", v)
		}
	}
}

// with makes a vector of rbd du or radosgw-admin bucket stats of Ceph 20, changed by edit.
func with(t *testing.T, name cephcmd.Name, edit func([]string) []string) []string {
	s, ok := cephcmd.LookupTool(name)
	if !ok {
		t.Fatalf("no entry %s", name)
	}
	head := s.HeadFor(cephcmd.Tentacle)
	for _, v := range toolVectors(t) {
		if len(v) >= len(head) && slices.Equal(v[:len(head)], head) {
			return edit(slices.Clone(v))
		}
	}
	t.Fatalf("no vector of %s", name)
	return nil
}

func insertAt(at int, words ...string) func([]string) []string {
	return func(v []string) []string { return slices.Insert(v, at, words...) }
}

func replaceWord(old, new string) func([]string) []string {
	return func(v []string) []string {
		// A word that is not there (a changed table) leaves the vector as it is: the test then fails, it does not panic.
		if i := slices.Index(v, old); i >= 0 {
			v[i] = new
		}
		return v
	}
}

// The closed form refuses, of its own and whatever the table says, every vector that is not one of its reads: another
// identity, another configuration, a write verb, an option of the daemon, a flag twice. The refused words catch the
// same once more.
func TestToolFormRefusesTheKnownBad(t *testing.T) {
	bad := map[string][]string{
		"--name client.admin":          with(t, cephcmd.CmdRGWBucketStats, insertAt(1, "--name", "client.admin")),
		"-n client.admin":              with(t, cephcmd.CmdRGWBucketStats, insertAt(1, "-n", "client.admin")),
		"a second --id":                with(t, cephcmd.CmdRGWBucketStats, insertAt(1, "--id", "admin")),
		"-i admin":                     with(t, cephcmd.CmdRBDDu, insertAt(1, "-i", "admin")),
		"--user":                       with(t, cephcmd.CmdRBDDu, insertAt(1, "--user", "admin")),
		"-c":                           with(t, cephcmd.CmdRBDDu, insertAt(1, "-c", "/etc/ceph/other.conf")),
		"--conf":                       with(t, cephcmd.CmdRGWBucketStats, insertAt(1, "--conf", "/etc/ceph/other.conf")),
		"--keyfile":                    with(t, cephcmd.CmdRBDDu, insertAt(1, "--keyfile", "/root/k")),
		"-m":                           with(t, cephcmd.CmdRBDDu, insertAt(1, "-m", "192.0.2.1")),
		"--admin-socket":               with(t, cephcmd.CmdRBDDu, insertAt(1, "--admin-socket", "/run/x.asok")),
		"--log-file":                   with(t, cephcmd.CmdRBDDu, insertAt(1, "--log-file", "/tmp/x")),
		"sparsify":                     with(t, cephcmd.CmdRBDDu, replaceWord("du", "sparsify")),
		"user suspend":                 with(t, cephcmd.CmdRGWUserStats, replaceWord("stats", "suspend")),
		"bucket rewrite":               with(t, cephcmd.CmdRGWBucketStats, replaceWord("stats", "rewrite")),
		"--rgw-enable-gc-threads true": with(t, cephcmd.CmdRGWBucketStats, insertAt(1, "--rgw-enable-gc-threads", "true")),
		"--rgw_enable_gc_threads true": with(t, cephcmd.CmdRGWBucketStats, insertAt(1, "--rgw_enable_gc_threads", "true")),
		"--rgw_cache_enabled true":     with(t, cephcmd.CmdRGWBucketStats, replaceWord("false", "true")),
		"a flag twice":                 with(t, cephcmd.CmdRBDDu, insertAt(1, "--pool", "other")),
		"a flag of the other program":  with(t, cephcmd.CmdRBDDu, insertAt(1, "--bucket", "photos")),
		"--version with words":         with(t, cephcmd.CmdRGWBucketStats, insertAt(1, "--version")),
		"metadata get of a user":       with(t, cephcmd.CmdRGWBucketInstance, replaceWord("bucket.instance:acme/photos:abc.123.1", "user:alice")),
		"another program":              with(t, cephcmd.CmdRBDDu, replaceWord("rbd", "rados")),
		"a value that reads as a flag": with(t, cephcmd.CmdRBDDu, replaceWord("vms", "-c")),
	}
	for what, v := range bad {
		if closedToolForm(v) {
			t.Errorf("%s: the closed form takes %q", what, v)
		}
		if _, ok := toolVector(v); ok {
			t.Errorf("%s: the runner takes %q", what, v)
		}
	}
	// The second net: the refused words, apart from the closed form.
	for _, what := range []string{"--name client.admin", "-n client.admin", "a second --id", "-i admin", "--user", "-c", "--conf", "--keyfile", "-m", "--admin-socket", "--log-file", "sparsify", "user suspend", "bucket rewrite", "--rgw-enable-gc-threads true", "--rgw_enable_gc_threads true"} {
		if !refusedToolVector(bad[what]) {
			t.Errorf("%s: the refused words let %q through", what, bad[what])
		}
	}
}

// The vector sent to a node names exactly one identity, the user of the program, at its fixed place.
func TestToolFormNamesOneIdentity(t *testing.T) {
	v := with(t, cephcmd.CmdRBDDu, func(v []string) []string { return v })
	out := append([]string{"rbd", "--cluster", "backup", "--id", "ro-rbd"}, v[1:]...)
	if !identityOnce(out, len(v)-1, "ro-rbd") {
		t.Errorf("one identity refused: %q", out)
	}
	for what, o := range map[string][]string{
		"another user":       append([]string{"rbd", "--id", "admin"}, v[1:]...),
		"two ids":            append([]string{"rbd", "--id", "ro-rbd", "--id", "admin"}, v[1:]...),
		"an id and a name":   append([]string{"rbd", "--name", "client.admin", "--id", "ro-rbd"}, v[1:]...),
		"no id":              append([]string{"rbd"}, v[1:]...),
		"the id out of turn": append(append([]string{"rbd"}, v[1:]...), "--id", "ro-rbd"),
	} {
		if identityOnce(o, len(v)-1, "ro-rbd") {
			t.Errorf("%s: taken: %q", what, o)
		}
	}
}

// A bucket named like a key word (secret-photos, my-access-key) is a name, not a word: its bucket instance key, which
// has a form of its own, is read.
func TestABucketNamedLikeAKeyIsRead(t *testing.T) {
	for _, key := range []string{"bucket.instance:secret-photos:abc.1", "bucket.instance:acme/my-access-key:abc.1"} {
		v := with(t, cephcmd.CmdRGWBucketInstance, replaceWord("bucket.instance:acme/photos:abc.123.1", key))
		if _, ok := toolVector(v); !ok {
			t.Errorf("refused: %q", v)
		}
	}
	// The exception is that one key: a key word anywhere else is still refused.
	if v := with(t, cephcmd.CmdRGWBucketInstance, replaceWord("bucket.instance:acme/photos:abc.123.1", "user:secret")); !refusedToolVector(v) {
		t.Errorf("taken: %q", v)
	}
}
