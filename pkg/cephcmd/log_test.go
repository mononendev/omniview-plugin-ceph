package cephcmd_test

import (
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

func line(stamp, message string) string {
	return `{"name":"mon.a","stamp":"` + stamp + `","channel":"cluster","priority":"[WRN]","message":"` + message + `"}`
}

// The log dates a check from the line that raised it, a flag from the line that first listed it, and forgets both when
// they are cleared. A flag that only an update line lists may be older than the log: it gets no time.
func TestLogDatesChecksAndFlags(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		name   string
		lines  []string
		raised map[string]string
		flags  map[string]string
	}{
		{"raised, updated, cleared", []string{
			line("2026-12-01T10:00:00.000000+0000", "Health check failed: 1 osds down (OSD_DOWN)"),
			line("2026-12-01T10:00:05.000000+0000", "Health check update: 2 osds down (OSD_DOWN)"),
			line("2026-12-01T10:00:06.000000+0000", "Health check failed: Reduced data availability: 1 pg peering (PG_AVAILABILITY)"),
			line("2026-12-01T10:00:09.000000+0000", "Health check cleared: PG_AVAILABILITY (was: Reduced data availability: 1 pg peering)"),
			line("2026-12-01T10:00:10.000000+0000", "osd.3 marked down"),
		}, map[string]string{"OSD_DOWN": "2026-12-01T10:00:00Z"}, map[string]string{}},
		{"flags set one by one", []string{
			line("2026-12-01T10:00:00.000000+0000", "Health check failed: noout flag(s) set (OSDMAP_FLAGS)"),
			line("2026-12-01T11:00:00.000000+0000", "Health check update: noout,noscrub flag(s) set (OSDMAP_FLAGS)"),
			line("2026-12-01T12:00:00.000000+0000", "Health check update: noscrub,pauserd,pausewr flag(s) set (OSDMAP_FLAGS)"),
		}, map[string]string{"OSDMAP_FLAGS": "2026-12-01T10:00:00Z"},
			map[string]string{"noscrub": "2026-12-01T11:00:00Z", "pauserd": "2026-12-01T12:00:00Z", "pausewr": "2026-12-01T12:00:00Z"}},
		{"set before the log", []string{
			line("2026-12-01T11:00:00.000000+0000", "Health check update: noout,noscrub flag(s) set (OSDMAP_FLAGS)"),
			line("2026-12-01T12:00:00.000000+0000", "Health check update: noout,noscrub,norebalance flag(s) set (OSDMAP_FLAGS)"),
		}, map[string]string{}, map[string]string{"norebalance": "2026-12-01T12:00:00Z"}},
		{"cleared and set again", []string{
			line("2026-12-01T10:00:00.000000+0000", "Health check failed: noout flag(s) set (OSDMAP_FLAGS)"),
			line("2026-12-01T10:30:00.000000+0000", "Health check cleared: OSDMAP_FLAGS (was: noout flag(s) set)"),
			line("2026-12-01T11:00:00.000000+0000", "Health check failed: noout flag(s) set (OSDMAP_FLAGS)"),
		}, map[string]string{"OSDMAP_FLAGS": "2026-12-01T11:00:00Z"}, map[string]string{"noout": "2026-12-01T11:00:00Z"}},
		{"empty", nil, map[string]string{}, map[string]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "["
			for i, l := range tc.lines {
				if i > 0 {
					body += ","
				}
				body += l
			}
			v, err := cephcmd.LogLast(cephcmd.LogShort).Decode([]byte(body + "]"))
			if err != nil {
				t.Fatal(err)
			}
			if v.Lines != len(tc.lines) {
				t.Errorf("lines %d", v.Lines)
			}
			for want, got := range map[*map[string]string]map[string]time.Time{&tc.raised: v.Raised, &tc.flags: v.Flags} {
				if len(got) != len(*want) {
					t.Errorf("got %v, want %v", got, *want)
				}
				for k, s := range *want {
					if !got[k].Equal(at(s)) {
						t.Errorf("%s: %v, want %s", k, got[k], s)
					}
				}
			}
		})
	}
	if _, err := cephcmd.LogLast(cephcmd.LogShort).Decode([]byte(`[{"stamp":"yesterday","message":"x"}]`)); err == nil {
		t.Error("a line without a time was read")
	}
}

// The log says when each OSD last went down after its last boot, by the lines of the monitors that mark it down: a
// clean stop, a failure that its peers report, and a missing beacon. A boot after it forgets the down (CephChecksProof:
// the down_stamp of the OSD map keeps the time of an older down when an OSD stops cleanly).
func TestLogDatesDownOSDs(t *testing.T) {
	body := "[" + line("2026-12-01T10:00:00.000000+0000", "osd.2 marked itself down and dead") + "," +
		line("2026-12-01T10:05:00.000000+0000", "osd.2 [v2:10.0.0.2:6800/1234,v1:10.0.0.2:6801/1234] boot") + "," +
		line("2026-12-01T10:06:00.000000+0000", "osd.0 failed (root=default,host=a) (2 reporters from different host after 21.0 >= grace 20.0)") + "," +
		line("2026-12-01T10:07:00.000000+0000", "osd.1 marked down after no beacon for 900.5 seconds") + "," +
		line("2026-12-01T10:08:00.000000+0000", "osd.4 marked itself down") + "," +
		line("2026-12-01T10:09:00.000000+0000", "osd.5 failed (root=default,host=b) (connection refused reported by osd.4)") + "," +
		line("2026-12-01T10:10:00.000000+0000", "osd.12 marked itself dead as of e44") + "]"
	v, err := cephcmd.LogLast(cephcmd.LogShort).Decode([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	want := map[int32]string{0: "10:06", 1: "10:07", 4: "10:08", 5: "10:09"}
	if len(v.Down) != len(want) {
		t.Errorf("down: %v", v.Down)
	}
	for id, hm := range want {
		if got := v.Down[id].Format("15:04"); got != hm {
			t.Errorf("osd.%d down at %s, want %s", id, got, hm)
		}
	}
	if len(v.Boot) != 1 || v.Boot[2].Format("15:04") != "10:05" {
		t.Errorf("boot: %v", v.Boot)
	}
}
