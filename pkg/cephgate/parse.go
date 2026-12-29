package cephgate

import (
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// The parser reads an argument vector back into a write. It shares nothing with render on purpose: its words, its
// flags and its limit are written out here again, so that a fault in one of them, or a careless change of the table,
// makes the two disagree and the gate refuse.

// parseMaxIDs is the most OSD ids the parser reads. It must equal cephcmd.MaxChangeOSDs; a test holds that.
const parseMaxIDs = 4

var (
	parseTimeout = regexp.MustCompile(`^[1-9][0-9]?$`)
	parseID      = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})$`)
	parsePGID    = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9a-f][0-9a-f]{0,7})$`)
	parseFlags   = map[string]bool{"noout": true, "norebalance": true, "nobackfill": true, "norecover": true, "noscrub": true, "nodeep-scrub": true}
	parseUpmaps  = map[string]Verb{"rm-pg-upmap": VerbRmUpmap, "rm-pg-upmap-items": VerbRmUpmapItems, "rm-pg-upmap-primary": VerbRmUpmapPrimary}
)

var errParse = errors.New("cephgate: the argument vector is not a write of the gate")

// hostile says whether a word may never stand in a write, wherever it stands. It is checked before the grammar, so that
// a later loosening of the grammar still does not let these through.
func hostile(word string) bool {
	switch {
	case word == "":
		return true
	case word == "any" || word == "all" || word == "--force" || word == "--yes-i-really-mean-it":
		return true
	case strings.ContainsAny(word, "*?~/\\ ;|&$`'\"<>()[]{}=,"):
		return true
	case strings.Contains(word, "yes-i-really"), strings.Contains(word, "force"), strings.Contains(word, ".."):
		return true
	case strings.HasPrefix(word, "-") && word != "--connect-timeout" && word != "--format":
		return true
	}
	for _, r := range word {
		if r < 0x21 || r > 0x7e {
			return true
		}
	}
	return false
}

// parse reads argv as exactly one write: `--connect-timeout N osd <verb> <params> --format json`.
func parse(argv []string) (Write, error) {
	for _, w := range argv {
		if hostile(w) {
			return Write{}, errParse
		}
	}
	n := len(argv)
	if n < 7 || argv[0] != "--connect-timeout" || !parseTimeout.MatchString(argv[1]) || argv[2] != "osd" ||
		argv[n-2] != "--format" || argv[n-1] != "json" {
		return Write{}, errParse
	}
	verb, rest := argv[3], argv[4:n-2]
	switch verb {
	case "set", "unset":
		if len(rest) != 1 || !parseFlags[rest[0]] {
			return Write{}, errParse
		}
		v := VerbSet
		if verb == "unset" {
			v = VerbUnset
		}
		return Write{verb: v, flag: cephcmd.Flag(rest[0])}, nil
	case "out", "in":
		if len(rest) < 1 || len(rest) > parseMaxIDs {
			return Write{}, errParse
		}
		ids := make([]int32, len(rest))
		for i, w := range rest {
			if !parseID.MatchString(w) {
				return Write{}, errParse
			}
			id, err := strconv.ParseInt(w, 10, 32)
			if err != nil || (i > 0 && int32(id) <= ids[i-1]) {
				return Write{}, errParse
			}
			ids[i] = int32(id)
		}
		v := VerbOut
		if verb == "in" {
			v = VerbIn
		}
		return Write{verb: v, ids: ids}, nil
	}
	v, ok := parseUpmaps[verb]
	if !ok || len(rest) != 1 || !parsePGID.MatchString(rest[0]) {
		return Write{}, errParse
	}
	pool, ps, _ := strings.Cut(rest[0], ".")
	p, err1 := strconv.ParseInt(pool, 10, 64)
	s, err2 := strconv.ParseUint(ps, 16, 32)
	if err1 != nil || err2 != nil {
		return Write{}, errParse
	}
	return Write{verb: v, pool: p, ps: uint32(s)}, nil
}

// agree renders w and reads it back: the vector, only when the reading is w again and renders to the same vector.
func agree(w Write) ([]string, error) {
	argv := render(w)
	if argv == nil {
		return nil, errParse
	}
	back, err := parse(argv)
	if err != nil || !back.equal(w) {
		return nil, errParse
	}
	again := render(back)
	if len(again) != len(argv) {
		return nil, errParse
	}
	for i := range argv {
		if again[i] != argv[i] {
			return nil, errParse
		}
	}
	return argv, nil
}
