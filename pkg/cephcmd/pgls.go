package cephcmd

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// pgLsStates are the states that `pg ls` lists for PGLsNotClean: a PG in any of them can have members that miss
// objects or objects on an OSD outside its sets. Ceph lists a PG that has any of them.
var pgLsStates = []string{"degraded", "undersized", "remapped", "peered", "recovering", "recovery_wait", "recovery_toofull",
	"forced_recovery", "backfilling", "backfill_wait", "backfill_toofull", "forced_backfill", "recovery_unfound", "backfill_unfound"}

// InPGLs says whether PGLsNotClean lists a PG in this state.
func InPGLs(state string) bool {
	for w := range strings.SplitSeq(state, "+") {
		if slices.Contains(pgLsStates, w) {
			return true
		}
	}
	return false
}

// PGShard is a member of a PG: an OSD, and for erasure coding the shard it holds (-1 for replicas).
type PGShard struct {
	OSD   int32
	Shard int
}

// PGLocation is a set of members that holds the same objects, and how many.
type PGLocation struct {
	Shards  []PGShard
	Objects int64
}

// PGDetail is one PG of `pg ls <states>`, with what Ceph knows of where its objects are.
type PGDetail struct {
	PGID         PGID
	State        string
	Up, Acting   []int32 // NoOSD marks a hole
	StatsInvalid bool
	// Located: the answer has avail_no_missing and object_location_counts (an older Ceph may not).
	Located bool
	// AvailNoMissing are the members that miss no object.
	AvailNoMissing []PGShard
	// Locations say where each object of the PG is: every location set, with the number of objects it holds. An
	// empty set holds unfound objects.
	Locations []PGLocation
	// Objects and Unfound are stat_sum.num_objects and num_objects_unfound.
	Objects, Unfound int64
}

// PGDetailReport is the decoded output of `ceph pg ls <states>`.
type PGDetailReport struct {
	Ready *bool
	PGs   []PGDetail // sorted by PGID
}

type pgDetailJSON struct {
	pgBriefJSON
	StatsInvalid   *bool    `json:"stats_invalid"`
	AvailNoMissing []string `json:"avail_no_missing"`
	Locations      []struct {
		Shards  *string `json:"shards"`
		Objects *int64  `json:"objects"`
	} `json:"object_location_counts"`
	StatSum *struct {
		Objects *int64 `json:"num_objects"`
		Unfound *int64 `json:"num_objects_unfound"`
	} `json:"stat_sum"`
}

// decode checks one PG: the fields of pgs_brief, which pg ls has too, and what pg ls adds.
func (j *pgDetailJSON) decode(p string) (PGDetail, error) {
	b, err := j.pgBriefJSON.decode(p)
	if err != nil {
		return PGDetail{}, err
	}
	out := PGDetail{PGID: b.PGID, State: b.State, Up: b.Up, Acting: b.Acting, StatsInvalid: j.StatsInvalid != nil && *j.StatsInvalid}
	if j.StatSum == nil {
		return out, perr(p+".stat_sum", "missing")
	}
	if out.Objects, err = need(j.StatSum.Objects, p+".stat_sum.num_objects"); err != nil {
		return out, err
	}
	if out.Unfound, err = need(j.StatSum.Unfound, p+".stat_sum.num_objects_unfound"); err != nil {
		return out, err
	}
	if j.AvailNoMissing == nil || j.Locations == nil {
		return out, nil
	}
	out.Located = true
	if out.AvailNoMissing, err = parseShards(strings.Join(j.AvailNoMissing, ","), p+".avail_no_missing"); err != nil {
		return out, err
	}
	for i, l := range j.Locations {
		lp := index(p+".object_location_counts", i)
		s, err := need(l.Shards, lp+".shards")
		if err != nil {
			return out, err
		}
		n, err := need(l.Objects, lp+".objects")
		if err != nil {
			return out, err
		}
		if n < 0 {
			return out, perr(lp+".objects", "negative")
		}
		shards, err := parseShards(s, lp+".shards")
		if err != nil {
			return out, err
		}
		out.Locations = append(out.Locations, PGLocation{Shards: shards, Objects: n})
	}
	return out, nil
}

// parseShards reads Ceph's form of a set of PG members: "1,2" for replicas, "1(0),2(1)" for erasure coding.
func parseShards(s, path string) ([]PGShard, error) {
	out := []PGShard{}
	if s == "" {
		return out, nil
	}
	for part := range strings.SplitSeq(s, ",") {
		osd, shard, ok := part, "", false
		if i := strings.IndexByte(part, '('); i >= 0 {
			osd, shard, ok = part[:i], strings.TrimSuffix(part[i+1:], ")"), true
			if !strings.HasSuffix(part, ")") {
				return nil, perr(path, "invalid shard")
			}
		}
		o, err := strconv.ParseInt(osd, 10, 64)
		if err != nil {
			return nil, perr(path, "invalid OSD id")
		}
		id, err := osdID(o, path)
		if err != nil {
			return nil, err
		}
		sh := -1
		if ok {
			n, err := strconv.Atoi(shard)
			if err != nil || n < 0 || n > 255 {
				return nil, perr(path, "invalid shard")
			}
			sh = n
		}
		out = append(out, PGShard{OSD: id, Shard: sh})
	}
	return out, nil
}

func decodePGDetails(b []byte) (*PGDetailReport, error) {
	// Ceph answers {"pg_ready":true} without pg_stats when no PG has one of the states.
	var env struct {
		Ready *flexBool       `json:"pg_ready"`
		Stats json.RawMessage `json:"pg_stats"`
	}
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '{' {
		if err := unmarshal(b, &env, ""); err != nil {
			return nil, err
		}
		if env.Ready != nil && env.Stats == nil {
			return &PGDetailReport{Ready: boolp(env.Ready), PGs: []PGDetail{}}, nil
		}
	}
	rows, ready, path, err := pgStatsEnvelope(b)
	if err != nil {
		return nil, err
	}
	out := &PGDetailReport{Ready: ready, PGs: []PGDetail{}}
	seen := map[PGID]struct{}{}
	err = eachElem(rows, path, func(i int, j *pgDetailJSON) error {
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
	slices.SortFunc(out.PGs, func(a, b PGDetail) int { return a.PGID.Compare(b.PGID) })
	return out, nil
}

// PGLsNotClean builds `ceph pg ls` with the states of pgLsStates.
func PGLsNotClean() Command[*PGDetailReport] { return newCmd(CmdPGLsNotClean, decodePGDetails) }
