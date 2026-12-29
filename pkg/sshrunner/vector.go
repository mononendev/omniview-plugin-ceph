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
// --connect-timeout of the entry, its prefix and fixed arguments, then the parameters of that entry in the form its
// constructor writes them, then `--format json`. Nothing else is run on a node, whatever it looks like.
func validVector(argv []string) bool {
	if len(argv) < 3 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return false
	}
	body := argv[:len(argv)-2]
	for _, spec := range cephcmd.Table() {
		head := append(append(spec.ConnectArgs(), spec.Prefix...), spec.Args...)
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

// pgid is a placement group id as cephcmd.PGIDText writes it.
var pgid = regexp.MustCompile(`^(0|[1-9][0-9]{0,18})\.(0|[1-9a-f][0-9a-f]{0,7})$`)

// validChangeVector says whether argv is the complete vector of a command that the change constructors of cephcmd
// build, in the form they write it: one of the six flags, 1 to 64 OSD ids in ascending order, or one pgid. Nothing
// else changes a cluster, whatever it looks like.
func validChangeVector(argv []string) bool {
	if len(argv) < 3 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return false
	}
	body := argv[:len(argv)-2]
	for _, spec := range cephcmd.ChangeTable() {
		head := append(spec.ConnectArgs(), spec.Prefix...)
		if len(body) <= len(head) || !slices.Equal(body[:len(head)], head) {
			continue
		}
		rest := body[len(head):]
		switch spec.Name {
		case cephcmd.CmdOSDSet, cephcmd.CmdOSDUnset:
			return len(rest) == 1 && slices.Contains(cephcmd.ChangeFlags, cephcmd.Flag(rest[0]))
		case cephcmd.CmdOSDOut, cephcmd.CmdOSDIn:
			if len(rest) > cephcmd.MaxChangeOSDs {
				return false
			}
			last := int64(-1)
			for _, w := range rest {
				id, err := strconv.ParseInt(w, 10, 32)
				if !number.MatchString(w) || err != nil || id <= last {
					return false
				}
				last = id
			}
			return true
		default:
			return len(rest) == 1 && pgid.MatchString(rest[0])
		}
	}
	return false
}

func validParams(name cephcmd.Name, rest []string) bool {
	switch name {
	case cephcmd.CmdOSDTree:
		return len(rest) == 0 || (len(rest) == 1 && number.MatchString(rest[0]))
	case cephcmd.CmdECProfileGet:
		return len(rest) == 1 && profileName.MatchString(rest[0])
	case cephcmd.CmdLogLast:
		// The two lengths of cephcmd.LogLast, the info level, the cluster channel: the vectors it builds, nothing else.
		return len(rest) == 3 && (rest[0] == strconv.Itoa(cephcmd.LogShort) || rest[0] == strconv.Itoa(cephcmd.LogLong)) &&
			rest[1] == "info" && rest[2] == "cluster"
	default:
		return len(rest) == 0
	}
}
