package cephcmd_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
)

var releases = []string{"reef", "squid", "tentacle"}

func fixture(t testing.TB, rel, file string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "fixtures", rel, file))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func commands(t testing.TB) []cephcmd.AnyCommand {
	ecg, _ := cephcmd.ECProfileGet("default")
	return []cephcmd.AnyCommand{cephcmd.Status(), cephcmd.HealthDetail(), cephcmd.OSDDump(), cephcmd.OSDCrushDump(),
		cephcmd.OSDTree(41), cephcmd.OSDDFTree(), cephcmd.PGDumpBrief(), cephcmd.PGDumpSummary(), cephcmd.PGLsNotClean(), cephcmd.PoolLsDetail(), cephcmd.DFDetail(),
		cephcmd.PoolStats(), cephcmd.ECProfileLs(), ecg, cephcmd.AutoscaleStatus(), cephcmd.BalancerStatus(),
		cephcmd.Progress(), cephcmd.ConfigDump(), cephcmd.OSDMetadata(), cephcmd.MonDump(), cephcmd.MgrDump(),
		cephcmd.FSDump(), cephcmd.Versions(), cephcmd.DeviceLs(), cephcmd.CrashLs(), cephcmd.LogLast(cephcmd.LogShort)}
}

func fileOf(t testing.TB, c cephcmd.AnyCommand) string {
	spec, params, err := cephcmdtest.Resolve(c.Argv().Words())
	if err != nil {
		t.Fatal(err)
	}
	return cephcmdtest.FileName(spec, params)
}

func TestFixturesDecodeEveryRelease(t *testing.T) {
	for _, rel := range releases {
		var unconf struct {
			Commands map[string]json.RawMessage `json:"commands"`
		}
		if err := json.Unmarshal(fixture(t, rel, "unconfirmed.json"), &unconf); err != nil {
			t.Fatal(err)
		}
		for _, c := range commands(t) {
			if _, err := c.DecodeAny(fixture(t, rel, fileOf(t, c))); err != nil {
				t.Errorf("%s %s: %v", rel, c.Name(), err)
			}
			if _, ok := unconf.Commands[string(c.Name())]; !ok {
				t.Errorf("%s: unconfirmed.json has no entry for %q", rel, c.Name())
			}
		}
	}
}

func TestFixtureValues(t *testing.T) {
	for _, rel := range releases {
		st, err := cephcmd.Status().Decode(fixture(t, rel, "status.json"))
		if err != nil {
			t.Fatal(err)
		}
		if st.FSID != "d6b2b6a4-5f3c-4c8e-9a51-2f0c1e7b9a10" || st.OSDMap.Epoch != 41 || st.Health.Status != "HEALTH_WARN" {
			t.Errorf("%s: status %+v", rel, st)
		}
		if r, ok := cephcmd.ParseReleaseName(st.MonMap.MinMonReleaseName); !ok || r.String() != rel {
			t.Errorf("%s: release %q", rel, st.MonMap.MinMonReleaseName)
		}
		// Absent rates are nil, present ones are values.
		if st.PGMap.ReadBytesSec == nil || *st.PGMap.ReadBytesSec != 1048576 || st.PGMap.RecoveringBytesPerSec != nil {
			t.Errorf("%s: rates %+v", rel, st.PGMap)
		}
		v, err := cephcmd.Versions().Decode(fixture(t, rel, "versions.json"))
		if err != nil {
			t.Fatal(err)
		}
		if rs := v.Releases(); len(rs) != 1 || rs[0].String() != rel {
			t.Errorf("%s: versions releases %v", rel, rs)
		}
		cd, err := cephcmd.OSDCrushDump().Decode(fixture(t, rel, "osd_crush_dump.json"))
		if err != nil {
			t.Fatal(err)
		}
		if (cd.Tunables.MSRDescents == nil) != (rel == "reef") {
			t.Errorf("%s: msr_descents presence wrong", rel)
		}
		io, err := cephcmd.PoolStats().Decode(fixture(t, rel, "osd_pool_stats.json"))
		if err != nil {
			t.Fatal(err)
		}
		if io[0].ReadBytesSec == nil || io[2].ReadBytesSec != nil {
			t.Errorf("%s: pool io absent vs zero: %+v %+v", rel, io[0], io[2])
		}
	}
}

// TestMalformedNamesPath checks that a bad value is reported with its
// location and without the bad input in the message.
func TestMalformedNamesPath(t *testing.T) {
	cases := []struct {
		cmd  cephcmd.AnyCommand
		file string
		edit func(map[string]any)
		path string
	}{
		{cephcmd.OSDDump(), "osd_dump.json", func(m map[string]any) {
			m["osds"].([]any)[3].(map[string]any)["up"] = "SECRET-LOOKING"
		}, "osds[3].up"},
		{cephcmd.OSDDump(), "osd_dump.json", func(m map[string]any) {
			m["pools"].([]any)[1].(map[string]any)["pg_num"] = -4
		}, "pools[1].pg_num"},
		{cephcmd.OSDDump(), "osd_dump.json", func(m map[string]any) { delete(m, "epoch") }, "epoch"},
		{cephcmd.Status(), "status.json", func(m map[string]any) {
			m["pgmap"].(map[string]any)["pgs_by_state"].([]any)[0].(map[string]any)["count"] = "x"
		}, "pgmap.pgs_by_state[0].count"},
		{cephcmd.Status(), "status.json", func(m map[string]any) {
			m["health"].(map[string]any)["checks"].(map[string]any)["OSD_DOWN"].(map[string]any)["severity"] = "HEALTH_BAD"
		}, "health.checks.OSD_DOWN.severity"},
		{cephcmd.OSDCrushDump(), "osd_crush_dump.json", func(m map[string]any) {
			m["buckets"].([]any)[2].(map[string]any)["items"].([]any)[1].(map[string]any)["weight"] = -1
		}, "buckets[2].items[1].weight"},
		{cephcmd.OSDCrushDump(), "osd_crush_dump.json", func(m map[string]any) {
			m["devices"].([]any)[2].(map[string]any)["id"] = 1 << 30
		}, "devices[2].id"},
		{cephcmd.HealthDetail(), "health_detail.json", func(m map[string]any) {
			m["checks"].(map[string]any)["OSD_DOWN"].(map[string]any)["detail"].([]any)[1].(map[string]any)["message"] = 7
		}, "checks.OSD_DOWN.detail[1].message"},
	}
	for _, c := range cases {
		var m map[string]any
		if err := json.Unmarshal(fixture(t, "squid", c.file), &m); err != nil {
			t.Fatal(err)
		}
		c.edit(m)
		b, _ := json.Marshal(m)
		_, err := c.cmd.DecodeAny(b)
		var e *cephcmd.Error
		if !errors.As(err, &e) || e.Kind != cephcmd.KindMalformed || !errors.Is(err, cephcmd.ErrMalformed) {
			t.Errorf("%s: want malformed, got %v", c.path, err)
			continue
		}
		if !strings.HasPrefix(e.Path, c.path) {
			t.Errorf("path %q, want %q (%v)", e.Path, c.path, err)
		}
		if strings.Contains(err.Error(), "SECRET-LOOKING") {
			t.Errorf("error quotes input: %v", err)
		}
	}
}

func TestUnknownFieldsTolerated(t *testing.T) {
	var m map[string]any
	if err := json.Unmarshal(fixture(t, "tentacle", "status.json"), &m); err != nil {
		t.Fatal(err)
	}
	m["future_field"] = map[string]any{"x": []any{1, 2}}
	m["pgmap"].(map[string]any)["new_counter"] = 5
	b, _ := json.Marshal(m)
	if _, err := cephcmd.Status().Decode(b); err != nil {
		t.Fatal(err)
	}
}

func TestTrailingAndTruncated(t *testing.T) {
	b := fixture(t, "reef", "osd_dump.json")
	for _, bad := range [][]byte{b[:len(b)/2], append(append([]byte{}, b...), []byte("{}")...), []byte(""), []byte("null")} {
		if _, err := cephcmd.OSDDump().Decode(bad); !errors.Is(err, cephcmd.ErrMalformed) {
			t.Errorf("accepted %d bytes: %v", len(bad), err)
		}
	}
}

func TestPGBriefBareArray(t *testing.T) {
	r, err := cephcmd.PGDumpBrief().Decode([]byte(`[{"pgid":"1.a","state":"active+clean","up":[1,2],"up_primary":1,"acting":[1,2],"acting_primary":1}]`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Ready != nil || len(r.PGs) != 1 || r.PGs[0].PGID.PS != 10 {
		t.Fatalf("%+v", r)
	}
	if _, err := cephcmd.PGDumpBrief().Decode([]byte(`[{"pgid":"1.a","state":"x","up":[1],"up_primary":1,"acting":[1],"acting_primary":1},{"pgid":"1.a","state":"x","up":[1],"up_primary":1,"acting":[1],"acting_primary":1}]`)); err == nil {
		t.Fatal("duplicate PG accepted")
	}
}

func TestFSDumpDecodes(t *testing.T) {
	b := []byte(`{"epoch":9,"standbys":[{"gid":5,"name":"c","rank":-1,"state":"up:standby"}],"filesystems":[{"id":1,"mdsmap":{"fs_name":"cephfs","max_mds":1,"metadata_pool":2,"data_pools":[3],"failed":[],"damaged":[],"info":{"gid_4":{"gid":4,"name":"a","rank":0,"state":"up:active"}}}}]}`)
	r, err := cephcmd.FSDump().Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Filesystems) != 1 || r.Filesystems[0].MDS[0].Name != "a" || r.Standbys[0].Rank != -1 {
		t.Fatalf("%+v", r)
	}
}

func TestIsSecretOption(t *testing.T) {
	for name, want := range map[string]bool{
		"rgw_crypt_s3_kms_encryption_keys":      true,
		"mgr/dashboard/jwt_token_ttl":           true,
		"rgw_keystone_admin_password":           true,
		"mgr/cephadm/ssh_identity_key":          true,
		"osd_pool_default_size":                 false,
		"osd_mclock_profile":                    false,
		"auth_allow_insecure_global_id_reclaim": true,
	} {
		if got := cephcmd.IsSecretOption(name); got != want {
			t.Errorf("IsSecretOption(%q) = %v", name, got)
		}
	}
}

// TestPythonModuleNumbers: manager modules written in Python print computed
// integers as floats (seen on Squid 19.2.2: autoscale-status logical_used).
// Quantities accept any non-negative float; ids and PG counts accept
// integral floats only.
func TestPythonModuleNumbers(t *testing.T) {
	rows, err := cephcmd.AutoscaleStatus().Decode([]byte(`[{"pool_id":2.0,"pool_name":"rbd","crush_root_id":-1.0,"pg_autoscale_mode":"on",
		"pg_num_target":32.0,"pg_num_ideal":64,"pg_num_final":32.0,"logical_used":1234567.5,"raw_used":3703702.5,
		"target_bytes":0.0,"subtree_capacity":1.2e13,"raw_used_rate":3.0,"capacity_ratio":0.001,"would_adjust":false,"bulk":false}]`))
	if err != nil {
		t.Fatal(err)
	}
	r := rows[0]
	if r.PoolID != 2 || *r.CrushRootID != -1 || *r.PGNumTarget != 32 || *r.LogicalUsed != 1234568 || *r.SubtreeCapacity != 12000000000000 {
		t.Fatalf("%+v", r)
	}
	for _, bad := range []string{`[{"pool_id":2.5,"pool_name":"x"}]`, `[{"pool_id":2,"pool_name":"x","pg_num_target":31.5}]`,
		`[{"pool_id":2,"pool_name":"x","logical_used":-1.0}]`, `[{"pool_id":2,"pool_name":"x","logical_used":1e400}]`} {
		if _, err := cephcmd.AutoscaleStatus().Decode([]byte(bad)); !errors.Is(err, cephcmd.ErrMalformed) {
			t.Errorf("accepted %s: %v", bad, err)
		}
	}
	// The recorded fixtures carry such floats.
	for _, rel := range releases {
		if !strings.Contains(string(fixture(t, rel, "osd_pool_autoscale-status.json")), `"logical_used":`) {
			t.Fatal("fixture lacks logical_used")
		}
	}
}

// TestRealTentacleShapes: shapes seen on a real Tentacle cluster.
func TestRealTentacleShapes(t *testing.T) {
	// pg ls of the states: where each object is. The sandbox's stray holder: acting [0] holds nothing, osd.1 all.
	stray, err := cephcmd.PGLsNotClean().Decode(fixture(t, "tentacle-live", "pg_ls.json"))
	if err != nil {
		t.Fatal(err)
	}
	if pg := stray.PGs[0]; pg.PGID.String() != "25.0" || !pg.Located || pg.Objects != 5 || !slices.Equal(pg.Acting, []int32{0}) ||
		!slices.Equal(pg.AvailNoMissing, []cephcmd.PGShard{{OSD: 1, Shard: -1}}) || len(pg.Locations) != 1 ||
		!slices.Equal(pg.Locations[0].Shards, []cephcmd.PGShard{{OSD: 1, Shard: -1}}) || pg.Locations[0].Objects != 5 {
		t.Errorf("stray holder %+v", pg)
	}
	ec, err := cephcmd.PGLsNotClean().Decode(fixture(t, "tentacle", "pg_ls.json"))
	if err != nil {
		t.Fatal(err)
	}
	if pg := ec.PGs[0]; !slices.Equal(pg.Locations[0].Shards, []cephcmd.PGShard{{OSD: 0, Shard: 2}, {OSD: 1, Shard: 0}}) || pg.Acting[1] != cephcmd.NoOSD {
		t.Errorf("erasure coding %+v", pg)
	}
	// No PG in those states: Ceph leaves out pg_stats. A release without the location fields is not located.
	if r, err := cephcmd.PGLsNotClean().Decode([]byte(`{"pg_ready":true}`)); err != nil || len(r.PGs) != 0 || r.PGs == nil {
		t.Errorf("no PG: %+v %v", r, err)
	}
	old, err := cephcmd.PGLsNotClean().Decode([]byte(`{"pg_ready":true,"pg_stats":[{"pgid":"1.a","state":"active+recovering","up":[1,2],"up_primary":1,` +
		`"acting":[1,2],"acting_primary":1,"stat_sum":{"num_objects":3,"num_objects_unfound":1}}]}`))
	if err != nil || old.PGs[0].Located || old.PGs[0].Unfound != 1 {
		t.Errorf("without locations: %+v %v", old, err)
	}
	for _, bad := range []string{`"1(x)"`, `"a"`, `"1(0"`, `"99999999"`} {
		if _, err := cephcmd.PGLsNotClean().Decode([]byte(`{"pg_stats":[{"pgid":"1.a","state":"active","up":[1],"up_primary":1,"acting":[1],"acting_primary":1,` +
			`"stat_sum":{"num_objects":1,"num_objects_unfound":0},"avail_no_missing":[],"object_location_counts":[{"shards":` + bad + `,"objects":1}]}]}`)); !errors.Is(err, cephcmd.ErrMalformed) {
			t.Errorf("shards %s: %v", bad, err)
		}
	}
	// pg dump pgs_brief always has pg_stats: without it the answer is malformed.
	if _, err := cephcmd.PGDumpBrief().Decode([]byte(`{"pg_ready":true}`)); !errors.Is(err, cephcmd.ErrMalformed) {
		t.Errorf("pgs_brief without pg_stats: %v", err)
	}
	// osd pool ls detail names the pool id pool_id.
	pools, err := cephcmd.PoolLsDetail().Decode([]byte(`[{"pool_id":3,"pool_name":"rbd","type":1,"size":3,"min_size":2,"crush_rule":0,` +
		`"pg_num":32,"pg_placement_num":32,"flags_names":"hashpspool","erasure_code_profile":"","application_metadata":{"rbd":{}}}]`))
	if err != nil || len(pools) != 1 || pools[0].ID != 3 || pools[0].Name != "rbd" {
		t.Errorf("pool ls detail: %+v %v", pools, err)
	}
}

// TestLiveTentacleDecodes: every command decodes the answers recorded on a
// real Tentacle cluster.
func TestLiveTentacleDecodes(t *testing.T) {
	for _, c := range commands(t) {
		if _, err := c.DecodeAny(fixture(t, "tentacle-live", fileOf(t, c))); err != nil {
			t.Errorf("%s: %v", c.Name(), err)
		}
	}
}

// TestCompletedProgressWithoutProgress: Tentacle keeps a finished autoscaler
// event in completed without a progress member (seen after a pool was
// deleted). The answer is read; an event in progress still needs it.
func TestCompletedProgressWithoutProgress(t *testing.T) {
	raw := []byte(`{"events":[],"completed":[{"message":"PG autoscaler decreasing pool 3 PGs from 32 to 1 (0s)",` +
		`"refs":{"pool":3},"started_at":1798391500.5,"finished_at":1798391510.25,"id":"3f6b0a1e-2c4d-4e8f-9a1b-0c2d3e4f5a6b"}]}`)
	r, err := cephcmd.Progress().Decode(raw)
	if err != nil || len(r.Completed) != 1 || r.Completed[0].Progress != nil {
		t.Fatalf("completed without progress: %+v %v", r, err)
	}
	if _, err := cephcmd.Progress().Decode([]byte(`{"events":[{"id":"x","message":"m"}],"completed":[]}`)); !errors.Is(err, cephcmd.ErrMalformed) {
		t.Errorf("an event in progress without progress: %v", err)
	}
}
