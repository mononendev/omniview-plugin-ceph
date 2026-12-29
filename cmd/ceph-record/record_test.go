package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

const fake = "11111111-2222-4333-8444-555555555555"

// TestRecordFromFixtures records the reef fixtures through the table and
// checks that the output is redacted and loads as a cluster.
func TestRecordFromFixtures(t *testing.T) {
	src, err := cephcmdtest.NewRunner(filepath.Join("..", "..", "pkg", "cephcmd", "testdata", "fixtures", "reef"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	var log bytes.Buffer
	if err := record(context.Background(), src, dir, fake, &log); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "FIXTURESECRETVALUE") || strings.Contains(log.String(), "pg_stats") {
		t.Fatal("log contains command output")
	}
	for _, spec := range cephcmd.Table() {
		if _, err := os.Stat(filepath.Join(dir, cephcmdtest.FileName(spec, []string{"default"}))); err != nil {
			t.Errorf("%s not recorded", spec.Name)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	// 24 table entries (the EC profile once per profile), record.json and unconfirmed.json.
	if len(files) < 26 {
		t.Fatalf("only %d files written", len(files))
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		for _, leak := range []string{"d6b2b6a4-5f3c-4c8e-9a51-2f0c1e7b9a10", "192.0.2.", "198.51.100.", "FIXTURE_MODEL_SN", "FIXTURESECRETVALUE", "high_client_ops"} {
			if bytes.Contains(b, []byte(leak)) {
				t.Errorf("%s still contains %q", filepath.Base(f), leak)
			}
		}
		if bytes.Contains(b, []byte(`"host00"`)) || bytes.Contains(b, []byte("host=host00")) {
			t.Errorf("%s still contains a host name", filepath.Base(f))
		}
	}
	r, err := cephcmdtest.NewRunner(dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: fake})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range cluster.Parts() {
		if st := s.Parts[p]; st.State != cluster.StateOK {
			t.Errorf("part %s: %+v", p, st)
		}
	}
	if s.Placement() == nil || len(s.Hosts) != 6 || !strings.HasPrefix(s.Hosts[0].Name, "host-") {
		t.Fatalf("placement %v hosts %+v", s.PlacementError, s.Hosts)
	}
	if s.Release.Name != "reef" {
		t.Fatalf("release %+v", s.Release)
	}
}

func TestRedactKeepsVersionLinesAndRefusesKeys(t *testing.T) {
	r := newRedactor(fake)
	if err := r.learn("osd metadata", []byte(`[{"id":0,"hostname":"ceph","device_ids":"sda=WDC_X_SER1"}]`)); err != nil {
		t.Fatal(err)
	}
	out, err := r.apply("versions", []byte(`{"overall":{"ceph version 19.2.1 (abc) squid (stable)":3},"x":"ceph down on ceph, addr [2001:db8:1::5]:6789 v2:10.1.2.3:3300"}`))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "ceph version 19.2.1") || strings.Contains(s, "10.1.2.3") || strings.Contains(s, "2001:db8:1::5") || strings.Contains(s, " on ceph") {
		t.Fatalf("redacted: %s", s)
	}
	if !reKey.MatchString("key = AQBMQh1jAAAAABAAp4F1V6fJp0X/VkKQjK5qbQ==") {
		t.Fatal("key pattern does not match a cephx key")
	}
}

// TestRedactMapsUUIDsAndKernels: OSD uuids are mapped the same way in every
// file, and kernel versions are replaced.
func TestRedactMapsUUIDsAndKernels(t *testing.T) {
	r := newRedactor(fake)
	const osdUUID = "5f0e9a2c-1b3d-4e8f-9a7b-6c5d4e3f2a10"
	dump, err := r.apply("osd dump", []byte(`{"fsid":"`+fake+`","osds":[{"osd":0,"uuid":"`+osdUUID+`"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := r.apply("osd metadata", []byte(`[{"id":0,"osd_fsid":"`+osdUUID+`","kernel_version":"7.0.14-30-pve","kernel_description":"#1 SMP"}]`))
	if err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{string(dump), string(meta)} {
		if strings.Contains(out, osdUUID) || strings.Contains(out, "pve") {
			t.Errorf("not redacted: %s", out)
		}
	}
	if !strings.Contains(string(dump), fake) {
		t.Errorf("fsid lost: %s", dump)
	}
	mapped := regexp.MustCompile(`0a1b2c3d-0000-4000-8000-[0-9a-f]{12}`)
	if a, b := mapped.FindString(string(dump)), mapped.FindString(string(meta)); a == "" || a != b {
		t.Errorf("uuid mapped to %q and %q", a, b)
	}
	if !strings.Contains(string(meta), `"kernel_version":"6.1.0-generic"`) {
		t.Errorf("kernel: %s", meta)
	}
}
