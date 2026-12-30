package cephcmd

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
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

// pgStatsEnvelope accepts {"pg_ready":..,"pg_stats":[...]} and a bare array.
func pgStatsEnvelope(b []byte) (rows json.RawMessage, ready *bool, path string, err error) {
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
		return nil, nil, "", perr("pg_stats", "missing")
	}
	return env.Stats, boolp(env.Ready), "pg_stats", nil
}

func decodePGBrief(b []byte) (*PGBriefReport, error) {
	rows, ready, path, err := pgStatsEnvelope(b)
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

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// PGSummary is the decoded output of `ceph pg dump summary`: only the time of the managers' placement-group statistics.
type PGSummary struct {
	// Stamp is when the active manager last folded the statistics of the OSDs into its placement-group map, by the
	// manager's clock: a time of the cluster, not of this computer.
	Stamp time.Time
}

func decodePGSummary(b []byte) (*PGSummary, error) {
	// Since Nautilus the summary stands in a pg_map member; older releases printed it bare.
	var env struct {
		Map   json.RawMessage `json:"pg_map"`
		Stamp *string         `json:"stamp"`
	}
	if err := unmarshal(b, &env, ""); err != nil {
		return nil, err
	}
	path, stamp := "stamp", env.Stamp
	if !isNull(env.Map) {
		var m struct {
			Stamp *string `json:"stamp"`
		}
		if err := unmarshal(env.Map, &m, "pg_map"); err != nil {
			return nil, err
		}
		path, stamp = "pg_map.stamp", m.Stamp
	}
	text, err := need(stamp, path)
	if err != nil {
		return nil, err
	}
	at, err := time.Parse(logStamp, text)
	if err != nil || at.Unix() <= 0 {
		return nil, perr(path, "not a time")
	}
	return &PGSummary{Stamp: at}, nil
}
