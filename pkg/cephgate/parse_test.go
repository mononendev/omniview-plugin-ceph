package cephgate

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// every write of every shape that a constructor makes.
func everyWrite(t *testing.T) []Write {
	t.Helper()
	var out []Write
	add := func(w Write, err error) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	for _, f := range cephcmd.ChangeFlags {
		add(SetFlag(f))
		add(UnsetFlag(f))
	}
	for _, ids := range [][]int32{{0}, {7}, {3, 1}, {0, 5, 63}, {1, 2, 3, 4}, {maxID}} {
		add(Out(ids))
		add(In(ids))
	}
	for _, tb := range []UpmapTable{TableUpmap, TableItems, TablePrimaries} {
		for _, pg := range [][2]int64{{0, 0}, {1, 0x1f}, {12, 0x3ff}, {maxPool, 0xffffffff}} {
			add(RmUpmap(tb, pg[0], uint32(pg[1])))
		}
	}
	return out
}

func TestTheParserReadsBackEveryWrite(t *testing.T) {
	if parseMaxIDs != cephcmd.MaxChangeOSDs {
		t.Fatalf("the parser reads %d ids, the table allows %d", parseMaxIDs, cephcmd.MaxChangeOSDs)
	}
	verbs := map[Verb]bool{}
	for _, w := range everyWrite(t) {
		argv, err := agree(w)
		if err != nil {
			t.Fatalf("%v: %v", render(w), err)
		}
		verbs[w.verb] = true
		if !strings.HasPrefix(w.Words(), "ceph osd ") {
			t.Errorf("words %q", w.Words())
		}
		if argv[len(argv)-2] != "--format" || argv[0] != "--connect-timeout" {
			t.Errorf("%v", argv)
		}
	}
	if len(verbs) != len(names) || len(names) != len(cephcmd.ChangeTable()) {
		t.Fatalf("verbs %v of %d entries", verbs, len(cephcmd.ChangeTable()))
	}
}

func TestTheArgvOfEachVerb(t *testing.T) {
	set, _ := SetFlag(cephcmd.FlagNoOut)
	out, _ := Out([]int32{3, 1})
	in, _ := In([]int32{7})
	rm, _ := RmUpmap(TableItems, 2, 0x1f)
	rp, _ := RmUpmap(TablePrimaries, 2, 0)
	ru, _ := RmUpmap(TableUpmap, 10, 255)
	for _, tc := range []struct {
		w    Write
		want string
	}{
		{set, "--connect-timeout 15 osd set noout --format json"},
		{out, "--connect-timeout 15 osd out 1 3 --format json"},
		{in, "--connect-timeout 15 osd in 7 --format json"},
		{rm, "--connect-timeout 15 osd rm-pg-upmap-items 2.1f --format json"},
		{rp, "--connect-timeout 15 osd rm-pg-upmap-primary 2.0 --format json"},
		{ru, "--connect-timeout 15 osd rm-pg-upmap 10.ff --format json"},
	} {
		if got := strings.Join(render(tc.w), " "); got != tc.want {
			t.Errorf("argv %q, want %q", got, tc.want)
		}
	}
}

func TestTheConstructorsRefuseBadParameters(t *testing.T) {
	for _, bad := range []cephcmd.Flag{"pause", "pauserd", "pausewr", "nodown", "noup", "noin", "full", "sortbitwise", "", "noout ", "noout;rm", "all", "any", "*"} {
		if _, err := SetFlag(bad); err == nil {
			t.Errorf("SetFlag(%q) accepted", bad)
		}
		if _, err := UnsetFlag(bad); err == nil {
			t.Errorf("UnsetFlag(%q) accepted", bad)
		}
	}
	five := []int32{1, 2, 3, 4, 5}
	for _, ids := range [][]int32{nil, {}, {-1}, {1, 1}, five, {maxID + 1}, {-2147483648}} {
		if _, err := Out(ids); err == nil {
			t.Errorf("Out(%v) accepted", ids)
		}
		if _, err := In(ids); err == nil {
			t.Errorf("In(%v) accepted", ids)
		}
	}
	for _, tb := range []UpmapTable{"", "pg_temp", "pg_upmap ", "all"} {
		if _, err := RmUpmap(tb, 1, 0); err == nil {
			t.Errorf("table %q accepted", tb)
		}
	}
	if _, err := RmUpmap(TableItems, -1, 0); err == nil {
		t.Error("negative pool accepted")
	}
	if _, err := RmUpmap(TableItems, maxPool+1, 0); err == nil {
		t.Error("huge pool accepted")
	}
	// A write made by hand, outside the constructors, renders to nothing.
	for _, w := range []Write{{}, {verb: VerbOut}, {verb: VerbOut, ids: []int32{2, 1}}, {verb: VerbOut, ids: []int32{1, 1}}, {verb: VerbSet, flag: "pause"},
		{verb: VerbOut, ids: []int32{1}, flag: "noout"}, {verb: VerbIn, ids: five}, {verb: 99}, {verb: VerbRmUpmap, pool: -1}} {
		if render(w) != nil || w.Words() != "" {
			t.Errorf("%+v renders to %v", w, render(w))
		}
		if _, err := agree(w); err == nil {
			t.Errorf("%+v agreed", w)
		}
	}
}

// The parser refuses each hostile form in each position, whatever the renderer did.
func TestTheParserRefusesHostileVectors(t *testing.T) {
	head := []string{"--connect-timeout", "15", "osd"}
	tail := []string{"--format", "json"}
	v := func(words ...string) []string { return append(append(slices.Clone(head), words...), tail...) }
	bad := [][]string{
		v("out", "any"), v("out", "all"), v("in", "all"), v("out", "*"), v("out", "1-3"), v("out", "1", "any"), v("out", "any", "1"),
		v("out", "host00"), v("out", "osd.1"), v("out"), v("in"), v("out", "1", "1"), v("out", "3", "1"), v("out", "-1"), v("out", "01"),
		v("out", "1", "2", "3", "4", "5"), v("out", "1", "--yes-i-really-mean-it"), v("set", "noout", "--yes-i-really-mean-it"),
		v("set", "noout", "--force"), v("set", "pause"), v("set", "noin"), v("set", "nodown"), v("set", "noup"), v("set"), v("set", "noout", "noout"),
		v("unset", "noout\n"), v("out", "1\x00"), v("out", "1\t2"), v("out", "１"), v("set", "noout;"), v("out", "1 2"),
		v("rm-pg-upmap-items", "1.zz"), v("rm-pg-upmap-items", "1.0", "2.0"), v("rm-pg-upmap-items", "x"), v("rm-pg-upmap-items", "1.00"),
		v("rm-pg-upmap-items", "-1.0"), v("rm-pg-upmap-items", "*"), v("rm-pg-upmap-items", "1.123456789"), v("rm", "1"), v("purge", "1"),
		v("destroy", "1"), v("lost", "1"), v("reweight", "1", "0"), v("crush", "rm", "osd.1"), v("pause"), v("down", "1"),
		{"--connect-timeout", "15", "config", "set", "global", "x", "y", "--format", "json"}, {"osd", "out", "1", "--format", "json"},
		{"--connect-timeout", "0", "osd", "out", "1", "--format", "json"}, {"--connect-timeout", "15", "osd", "out", "1", "--format", "plain"},
		{"--connect-timeout", "15", "osd", "out", "1"}, {"--connect-timeout", "15", "osd", "out", "1", "--format", "json", "extra"},
		append([]string{"--yes-i-really-mean-it"}, v("out", "1")...), nil, {},
	}
	for _, argv := range bad {
		if w, err := parse(argv); err == nil {
			t.Errorf("parsed %q as %+v", argv, w)
		}
	}
}

func TestATicketIsUsedOnceAndRunsOut(t *testing.T) {
	var zero *Ticket
	if _, err := zero.Argv(); err == nil {
		t.Fatal("a nil ticket gave a vector")
	}
	if _, err := (&Ticket{}).Argv(); err == nil {
		t.Fatal("an empty ticket gave a vector")
	}
	w, _ := Out([]int32{1})
	argv, _ := agree(w)
	tk := &Ticket{argv: argv, until: time.Now().Add(time.Minute)}
	if got, err := tk.Argv(); err != nil || !slices.Equal(got, argv) {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := tk.Argv(); err == nil {
		t.Fatal("a ticket gave its vector twice")
	}
	old := &Ticket{argv: argv, until: time.Now().Add(-time.Second)}
	if _, err := old.Argv(); err == nil {
		t.Fatal("a ticket that ran out gave its vector")
	}
	forged := &Ticket{argv: []string{"--connect-timeout", "15", "osd", "out", "any", "--format", "json"}, until: time.Now().Add(time.Minute)}
	if _, err := forged.Argv(); err == nil {
		t.Fatal("a ticket with a vector that is no write gave it")
	}
}

// The hostile words are refused before the grammar, wherever they stand.
func TestHostileWords(t *testing.T) {
	for _, w := range []string{"any", "all", "*", "1*", "--force", "force", "--yes-i-really-mean-it", "--yes-i-really-really-mean-it", "-1", "-f",
		"1..3", "a b", "x;y", "$(id)", "`id`", "a|b", "osd.1\x00", "\t", "", "é", "host~ssd", "a/b", "{1}", "[1]", "a=b", "a,b"} {
		if !hostile(w) {
			t.Errorf("%q is not refused", w)
		}
	}
	for _, w := range []string{"--connect-timeout", "15", "osd", "out", "in", "set", "unset", "noout", "nodeep-scrub", "rm-pg-upmap-items", "1.1f", "0", "--format", "json"} {
		if hostile(w) {
			t.Errorf("%q is refused", w)
		}
	}
}
