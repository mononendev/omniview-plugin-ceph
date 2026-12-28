package cluster

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// LoggedFlags are the cluster flags that Ceph reports in its health check OSDMAP_FLAGS, and so in its log. The flags
// that a cluster keeps for good (sortbitwise, recovery_deletes, ...) are not among them.
var LoggedFlags = []string{"pause", "pauserd", "pausewr", "noup", "nodown", "noout", "noin", "nobackfill", "norebalance",
	"norecover", "noscrub", "nodeep-scrub", "notieragent", "nosnaptrim", "noautoscale", "full"}

// readLog reads the health lines of the cluster log: the last LogShort lines, and the last LogLong when those do not
// date every check that is raised and every logged flag that is set. A check that neither dates keeps no time from the
// log, and Times.Seen dates it.
func (c *Cluster) readLog(ctx context.Context, rel cephcmd.Release) error {
	c.mu.Lock()
	began, after, mark := c.now(), c.st.statusReads, c.st.statusMark()
	codes, flags := c.st.raised()
	// What the long read did not date is not looked up again until it clears (CephReader, checks round 1).
	undated := map[string]bool{}
	for k := range c.st.undated {
		undated[k] = true
	}
	c.mu.Unlock()
	codes = slices.DeleteFunc(codes, func(c string) bool { return undated["check:"+c] })
	flags = slices.DeleteFunc(flags, func(f string) bool { return undated["flag:"+f] })
	start := time.Now()
	v, raw, err := cephcmd.Run(ctx, c.r, rel, cephcmd.LogLast(cephcmd.LogShort))
	size := len(raw)
	long := false
	if err == nil && !dates(v, codes, flags) {
		v, raw, err = cephcmd.Run(ctx, c.r, rel, cephcmd.LogLast(cephcmd.LogLong))
		size += len(raw)
		long = true
	}
	took := time.Since(start)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if err != nil {
		return c.failed(PartLog, now, err)
	}
	read := strings.Join(flags, ",")
	if c.st.osd != nil {
		read = strings.Join(c.st.osd.Flags, ",")
	}
	c.staged = append(c.staged, stagedRead{
		keep: func() {
			c.st.log, c.st.logFlags = v, read
			if long {
				if c.st.undated == nil {
					c.st.undated = map[string]bool{}
				}
				for _, code := range codes {
					if _, ok := v.Raised[code]; !ok {
						c.st.undated["check:"+code] = true
					}
				}
				for _, f := range flags {
					if _, ok := v.Flags[f]; !ok {
						c.st.undated["flag:"+f] = true
					}
				}
			}
			c.ok(PartLog, now, took, size)
			c.st.parts[PartLog].readStart, c.st.parts[PartLog].readAfter, c.st.parts[PartLog].mark = began, after, mark
		},
		drop: func() { c.gap(PartLog, now, took, size) },
	})
	return nil
}

// raised are the codes of the health checks that the newest status raises and the logged flags of the OSD map.
func (s *state) raised() (codes, flags []string) {
	if s.status != nil {
		for _, c := range s.status.Health.Checks {
			codes = append(codes, c.Code)
		}
	}
	if s.osd != nil {
		for _, f := range s.osd.Flags {
			if slices.Contains(LoggedFlags, f) {
				flags = append(flags, f)
			}
		}
	}
	return codes, flags
}

// dates says that the log dates every check and every flag.
func dates(v *cephcmd.LogReport, codes, flags []string) bool {
	for _, c := range codes {
		if _, ok := v.Raised[c]; !ok {
			return false
		}
	}
	for _, f := range flags {
		if _, ok := v.Flags[f]; !ok {
			return false
		}
	}
	return true
}

// times says from when what is wrong now has been so, and notes in st.firstSeen when this connection first saw each of
// them. c.mu must be held.
func (st *state) times(s *Snapshot, now time.Time) Times {
	t := Times{Checks: map[string]time.Time{}, Flags: map[string]time.Time{}, Seen: map[string]time.Time{}}
	codes, flags := st.raised()
	keys := make([]string, 0, len(codes)+len(flags))
	for _, c := range codes {
		keys = append(keys, "check:"+c)
		if st.log != nil {
			if at, ok := st.log.Raised[c]; ok {
				t.Checks[c] = at
			}
		}
	}
	for _, f := range flags {
		keys = append(keys, "flag:"+f)
		if st.log != nil {
			if at, ok := st.log.Flags[f]; ok {
				t.Flags[f] = at
			}
		}
	}
	for _, o := range s.OSDs {
		if o.Exists && !o.Up && !o.Destroyed {
			keys = append(keys, DownKey(o.ID))
		}
	}
	if st.firstSeen == nil {
		st.firstSeen = map[string]time.Time{}
	}
	// What is no longer so is seen anew when it comes back, and looked up in the log again. A part that has no data now
	// says nothing of it.
	for k := range st.firstSeen {
		if !slices.Contains(keys, k) && st.knows(k) {
			delete(st.firstSeen, k)
			delete(st.undated, k)
		}
	}
	for _, k := range keys {
		if _, ok := st.firstSeen[k]; !ok {
			st.firstSeen[k] = now.UTC().Truncate(time.Second)
		}
		t.Seen[k] = st.firstSeen[k]
	}
	t.DegradedFell = st.degradedFell
	return t
}

// DownKey is the key of Times.Seen of a down OSD.
func DownKey(id int32) string { return "down:osd." + strconv.Itoa(int(id)) }

// knows says that the state has the data that says whether key is so now.
func (st *state) knows(key string) bool {
	switch {
	case strings.HasPrefix(key, "check:"):
		return st.status != nil
	default:
		return st.osd != nil
	}
}
