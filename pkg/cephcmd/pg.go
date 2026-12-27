package cephcmd

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// PGID identifies a placement group.
type PGID struct {
	Pool int64
	PS   uint32
}

// String formats the id as Ceph does: "<pool>.<hex ps>".
func (p PGID) String() string {
	return strconv.FormatInt(p.Pool, 10) + "." + strconv.FormatUint(uint64(p.PS), 16)
}

// Compare orders ids by pool, then seed.
func (p PGID) Compare(q PGID) int {
	switch {
	case p.Pool < q.Pool:
		return -1
	case p.Pool > q.Pool:
		return 1
	case p.PS < q.PS:
		return -1
	case p.PS > q.PS:
		return 1
	}
	return 0
}

// ParsePGID parses "<pool>.<hex ps>".
func ParsePGID(s string) (PGID, bool) {
	a, b, ok := strings.Cut(s, ".")
	if !ok || a == "" || b == "" || len(b) > 8 {
		return PGID{}, false
	}
	pool, err := strconv.ParseInt(a, 10, 64)
	if err != nil || pool < 0 {
		return PGID{}, false
	}
	ps, err := strconv.ParseUint(b, 16, 32)
	if err != nil {
		return PGID{}, false
	}
	return PGID{Pool: pool, PS: uint32(ps)}, true
}

// StateWords splits a PG state ("active+undersized+degraded") into words.
func StateWords(state string) []string { return strings.Split(state, "+") }

// HasState reports whether the PG state string contains the word.
func HasState(state, word string) bool {
	for w := range strings.SplitSeq(state, "+") {
		if w == word {
			return true
		}
	}
	return false
}

// PGBrief is one row of `pg dump pgs_brief`.
type PGBrief struct {
	PGID          PGID
	State         string
	Up            []int32 // NoOSD marks a hole
	UpPrimary     int32   // -1 when none
	Acting        []int32
	ActingPrimary int32
}

// PGBriefReport is the decoded output of `ceph pg dump pgs_brief`.
type PGBriefReport struct {
	// Ready is the manager's pg_ready flag; nil when the output had none.
	Ready *bool
	PGs   []PGBrief // sorted by PGID
}

type pgBriefJSON struct {
	PGID          *string `json:"pgid"`
	State         *string `json:"state"`
	Up            []int64 `json:"up"`
	UpPrimary     *int64  `json:"up_primary"`
	Acting        []int64 `json:"acting"`
	ActingPrimary *int64  `json:"acting_primary"`
}

func primary(v *int64, path string) (int32, error) {
	x, err := need(v, path)
	if err != nil {
		return 0, err
	}
	if x == -1 {
		return -1, nil
	}
	return osdID(x, path)
}

func (j *pgBriefJSON) decode(p string) (PGBrief, error) {
	var out PGBrief
	s, err := need(j.PGID, p+".pgid")
	if err != nil {
		return out, err
	}
	id, ok := ParsePGID(s)
	if !ok {
		return out, perr(p+".pgid", "invalid PG id")
	}
	out.PGID = id
	if out.State, err = need(j.State, p+".state"); err != nil {
		return out, err
	}
	if out.State == "" {
		return out, perr(p+".state", "empty")
	}
	if j.Up == nil {
		return out, perr(p+".up", "missing")
	}
	if j.Acting == nil {
		return out, perr(p+".acting", "missing")
	}
	if out.Up, err = osdSet(j.Up, p+".up"); err != nil {
		return out, err
	}
	if out.Acting, err = osdSet(j.Acting, p+".acting"); err != nil {
		return out, err
	}
	if out.UpPrimary, err = primary(j.UpPrimary, p+".up_primary"); err != nil {
		return out, err
	}
	if out.ActingPrimary, err = primary(j.ActingPrimary, p+".acting_primary"); err != nil {
		return out, err
	}
	return out, nil
}

// pgStatsEnvelope accepts {"pg_ready":..,"pg_stats":[...]} and a bare array. absentIsEmpty: an answer without pg_stats
// lists no PG (pg ls with no PG in the states leaves it out); else it is malformed.
func pgStatsEnvelope(b []byte, absentIsEmpty bool) (rows json.RawMessage, ready *bool, path string, err error) {
	t := bytes.TrimSpace(b)
	if len(t) > 0 && t[0] == '[' {
		return t, nil, "", nil
	}
	var env struct {
		Ready *flexBool       `json:"pg_ready"`
		Stats json.RawMessage `json:"pg_stats"`
	}
	if err := unmarshal(b, &env, ""); err != nil {
		return nil, nil, "", err
	}
	if isNull(env.Stats) {
		if absentIsEmpty && env.Ready != nil {
			return json.RawMessage("[]"), boolp(env.Ready), "pg_stats", nil
		}
		return nil, nil, "", perr("pg_stats", "missing")
	}
	return env.Stats, boolp(env.Ready), "pg_stats", nil
}

func decodePGBrief(b []byte) (*PGBriefReport, error) {
	rows, ready, path, err := pgStatsEnvelope(b, false)
	if err != nil {
		return nil, err
	}
	out := &PGBriefReport{Ready: ready}
	seen := map[PGID]struct{}{}
	err = eachElem(rows, path, func(i int, j *pgBriefJSON) error {
		p := index(path, i)
		pg, err := j.decode(p)
		if err != nil {
			return err
		}
		if _, dup := seen[pg.PGID]; dup {
			return perr(p+".pgid", "duplicate PG")
		}
		seen[pg.PGID] = struct{}{}
		out.PGs = append(out.PGs, pg)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out.PGs, func(a, b PGBrief) int { return a.PGID.Compare(b.PGID) })
	return out, nil
}

// PGStat is one row of `pg ls`: the brief fields plus counters and stamps.
type PGStat struct {
	PGBrief
	Bytes              *uint64
	Objects            *uint64
	ObjectsDegraded    *uint64
	ObjectsMisplaced   *uint64
	ObjectsUnfound     *uint64
	StateStamp         string
	LastActive         string
	LastClean          string
	LastScrubStamp     string
	LastDeepScrubStamp string
}

// PGListReport is the decoded output of `ceph pg ls <states>`.
type PGListReport struct {
	Ready     *bool
	Total     int      // rows in the output
	PGs       []PGStat // at most the limit, in output order
	Truncated bool
}

type pgStatJSON struct {
	pgBriefJSON
	StatSum *struct {
		NumBytes            *flexUint `json:"num_bytes"`
		NumObjects          *flexUint `json:"num_objects"`
		NumObjectsDegraded  *flexUint `json:"num_objects_degraded"`
		NumObjectsMisplaced *flexUint `json:"num_objects_misplaced"`
		NumObjectsUnfound   *flexUint `json:"num_objects_unfound"`
	} `json:"stat_sum"`
	StateStamp         *string `json:"state_stamp"`
	LastActive         *string `json:"last_active"`
	LastClean          *string `json:"last_clean"`
	LastScrubStamp     *string `json:"last_scrub_stamp"`
	LastDeepScrubStamp *string `json:"last_deep_scrub_stamp"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func decodePGList(b []byte, limit int) (*PGListReport, error) {
	rows, ready, path, err := pgStatsEnvelope(b, true)
	if err != nil {
		return nil, err
	}
	out := &PGListReport{Ready: ready}
	err = eachElem(rows, path, func(i int, j *pgStatJSON) error {
		p := index(path, i)
		br, err := j.decode(p)
		if err != nil {
			return err
		}
		out.Total++
		if len(out.PGs) >= limit {
			out.Truncated = true
			return nil
		}
		st := PGStat{PGBrief: br, StateStamp: str(j.StateStamp), LastActive: str(j.LastActive), LastClean: str(j.LastClean),
			LastScrubStamp: str(j.LastScrubStamp), LastDeepScrubStamp: str(j.LastDeepScrubStamp)}
		if s := j.StatSum; s != nil {
			st.Bytes, st.Objects = u64p(s.NumBytes), u64p(s.NumObjects)
			st.ObjectsDegraded, st.ObjectsMisplaced, st.ObjectsUnfound = u64p(s.NumObjectsDegraded), u64p(s.NumObjectsMisplaced), u64p(s.NumObjectsUnfound)
		}
		out.PGs = append(out.PGs, st)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
