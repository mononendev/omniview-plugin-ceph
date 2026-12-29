package cephcmd

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The cluster log says when Ceph raised and cleared each health check, which no other command does. Its monitor keeps
// the last lines of every level together and `log last N info cluster` filters the last N of them, so a small N can
// hold no line of the info level at all.

// The two numbers of lines that the plugin asks for: a short read first, and a long one when the short one does not
// date every check that is raised.
const (
	LogShort = 500
	LogLong  = 10000
)

// LogReport is what the cluster log says of the health checks: when each one that it saw raised was raised, when each
// flag of the OSD map that it saw set was set, and when OSDs went down and booted. It holds no other text of the log.
type LogReport struct {
	// From is the time of the oldest line that the answer holds; zero when it holds none.
	From time.Time
	// Lines is the number of lines of the info level and above that the answer holds.
	Lines int
	// Raised maps the code of each health check that the log shows raised at its end to when it was raised.
	Raised map[string]time.Time
	// Flags maps each flag of the OSD map that the log shows set at its end to when it was set. A flag that was set
	// before the oldest line, and is in an update line only, is not in it.
	Flags map[string]time.Time
	// Down maps each OSD that a line of the monitors marks down after its last boot line to the time of that line: a
	// clean stop ("marked itself down"), a failure that its peers or a refused connection report ("failed (...)") and
	// a missing beacon. `ceph osd down` writes no such line.
	Down map[int32]time.Time
	// Boot maps each OSD to the time of its last boot line.
	Boot map[int32]time.Time
}

// LogLast builds `ceph log last <lines> info cluster`. lines is LogShort or LogLong.
func LogLast(lines int) Command[*LogReport] {
	if lines != LogLong {
		lines = LogShort
	}
	return newCmd(CmdLogLast, decodeLogLast, strconv.Itoa(lines), "info", "cluster")
}

var (
	reHealthRaised  = regexp.MustCompile(`^Health check (failed|update): (.*) \(([A-Z0-9_]+)\)$`)
	reHealthCleared = regexp.MustCompile(`^Health check cleared: ([A-Z0-9_]+) \(was: .*\)$`)
	// The lines of OSDMonitor (Reef, Squid, Tentacle) that mark an OSD down, and the one of its boot.
	reOSDDown = regexp.MustCompile(`^osd\.([0-9]{1,9}) (?:marked itself down(?: and dead)?|failed \(.*|marked down after no beacon for .*)$`)
	reOSDBoot = regexp.MustCompile(`^osd\.([0-9]{1,9}) \S.* boot$`)
)

// logStamp is the layout of the stamp of a line of the cluster log.
const logStamp = "2006-01-02T15:04:05.999999-0700"

// flagsOf reads the flags of a message of OSDMAP_FLAGS, "noout,noscrub flag(s) set".
func flagsOf(message string) []string {
	list, _, ok := strings.Cut(message, " flag(s) set")
	if !ok || list == "" {
		return nil
	}
	return strings.Split(list, ",")
}

func decodeLogLast(b []byte) (*LogReport, error) {
	out := &LogReport{Raised: map[string]time.Time{}, Flags: map[string]time.Time{}, Down: map[int32]time.Time{}, Boot: map[int32]time.Time{}}
	// flags is the set of flags that the last line of OSDMAP_FLAGS says, nil while no line says the whole set.
	var flags []string
	err := eachElem(b, "", func(i int, e *struct {
		Stamp   *string `json:"stamp"`
		Message *string `json:"message"`
	}) error {
		p := index("", i)
		stamp, err := need(e.Stamp, p+".stamp")
		if err != nil {
			return err
		}
		at, err := time.Parse(logStamp, stamp)
		if err != nil {
			return perr(p+".stamp", "not a time")
		}
		at = at.UTC()
		if out.Lines == 0 || at.Before(out.From) {
			out.From = at
		}
		out.Lines++
		message := str(e.Message)
		if m := reOSDDown.FindStringSubmatch(message); m != nil {
			id, _ := strconv.ParseInt(m[1], 10, 32)
			out.Down[int32(id)] = at
			return nil
		}
		if m := reOSDBoot.FindStringSubmatch(message); m != nil {
			id, _ := strconv.ParseInt(m[1], 10, 32)
			out.Boot[int32(id)] = at
			delete(out.Down, int32(id))
			return nil
		}
		if m := reHealthCleared.FindStringSubmatch(message); m != nil {
			delete(out.Raised, m[1])
			if m[1] == "OSDMAP_FLAGS" {
				flags = []string{}
				clear(out.Flags)
			}
			return nil
		}
		m := reHealthRaised.FindStringSubmatch(message)
		if m == nil {
			return nil
		}
		failed, code := m[1] == "failed", m[3]
		if failed {
			out.Raised[code] = at
		}
		if code != "OSDMAP_FLAGS" {
			return nil
		}
		now := flagsOf(m[2])
		switch {
		case failed:
			clear(out.Flags)
			for _, f := range now {
				out.Flags[f] = at
			}
		case flags != nil:
			// What the line adds to the set before it was set now; what it leaves out was cleared.
			for _, f := range now {
				if !slices.Contains(flags, f) {
					out.Flags[f] = at
				}
			}
			for f := range out.Flags {
				if !slices.Contains(now, f) {
					delete(out.Flags, f)
				}
			}
		}
		flags = now
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
