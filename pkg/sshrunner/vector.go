package sshrunner

import (
	"regexp"
	"slices"
	"strconv"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

var (
	profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	number      = regexp.MustCompile(`^(0|[1-9][0-9]{0,9})$`)
)

// validVector says whether argv is the complete vector of a command that the constructors of cephcmd build: the
// prefix and the fixed arguments of an entry of the table, then the parameters of that entry in the form its
// constructor writes them, then `--format json`. Nothing else is run on a node, whatever it looks like.
func validVector(argv []string) bool {
	if len(argv) < 3 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return false
	}
	body := argv[:len(argv)-2]
	for _, spec := range cephcmd.Table() {
		head := append(slices.Clone(spec.Prefix), spec.Args...)
		if len(body) < len(head) || !slices.Equal(body[:len(head)], head) {
			continue
		}
		// An entry whose words are a prefix of another's (`osd tree`, `osd tree …`) is told apart by its parameters.
		if validParams(spec.Name, body[len(head):]) {
			return true
		}
	}
	return false
}

func validParams(name cephcmd.Name, rest []string) bool {
	switch name {
	case cephcmd.CmdOSDTree:
		return len(rest) == 0 || (len(rest) == 1 && number.MatchString(rest[0]))
	case cephcmd.CmdPGLs:
		if len(rest) < 1 || len(rest) > 8 {
			return false
		}
		states := cephcmd.PGStates()
		for i, a := range rest {
			if !slices.Contains(states, cephcmd.PGState(a)) || slices.Contains(rest[:i], a) {
				return false
			}
		}
		return true
	case cephcmd.CmdECProfileGet:
		return len(rest) == 1 && profileName.MatchString(rest[0])
	case cephcmd.CmdOSDOKToStop, cephcmd.CmdOSDSafeToDestroy:
		return validOSDList(rest, name == cephcmd.CmdOSDOKToStop)
	default:
		return len(rest) == 0
	}
}

// validOSDList is the ids the constructors write (sorted, without repeats, each below 1<<22), then for ok-to-stop
// optionally `--max N`.
func validOSDList(rest []string, allowMax bool) bool {
	if allowMax && len(rest) >= 2 && rest[len(rest)-2] == "--max" {
		n, err := strconv.Atoi(rest[len(rest)-1])
		if err != nil || !number.MatchString(rest[len(rest)-1]) || n < 1 || n > cephcmd.MaxQueryOSDs {
			return false
		}
		rest = rest[:len(rest)-2]
	}
	if len(rest) < 1 || len(rest) > cephcmd.MaxQueryOSDs {
		return false
	}
	prev := -1
	for _, a := range rest {
		id, err := strconv.Atoi(a)
		if err != nil || !number.MatchString(a) || id <= prev || id >= 1<<22 {
			return false
		}
		prev = id
	}
	return true
}
