package cephcmd

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The fixtures of testdata/rgw are built from the source of radosgw-admin and the gateway of Ceph 18 (reef), 19 (squid)
// and 20 (tentacle): rgw_admin.cc, rgw_bucket.cc, rgw_acl.cc, rgw_basic_types.cc. They are not recordings of a cluster.
// Every place where Ceph could print an S3 key holds the placeholders below, which FixtureText fills in.
const (
	FakeAccessKey = "AKIAFAKEFAKE0000042Z"
	FakeSecretKey = "c2VjcmV0L2Zha2Uvc2VjcmV0K2tleS9mb3IvdGVzdHM"
)

var releases = []string{"reef", "squid", "tentacle"}

// FixtureText reads a fixture of testdata/rgw and puts the fake keys in the places that name them.
func FixtureText(t testing.TB, dir, release, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, release, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	s := strings.NewReplacer("@ACCESS@", FakeAccessKey, "@SECRET@", FakeSecretKey,
		"@SECRET_B64@", base64.StdEncoding.EncodeToString([]byte(FakeSecretKey))).Replace(string(b))
	return []byte(s)
}

func rgwFixture(t *testing.T, release, name string) []byte {
	return FixtureText(t, "testdata/rgw", release, name)
}

func forReleases(t *testing.T, f func(t *testing.T, rel string)) {
	for _, rel := range releases {
		t.Run(rel, func(t *testing.T) { f(t, rel) })
	}
}

func TestRGWNamesDecode(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		z, err := RGWZoneList().Decode(rgwFixture(t, rel, "zone_list"))
		if err != nil || z.DefaultID != "a1b2c3d4-0000-4000-8000-000000000001" || !slices.Equal(z.Names, []string{"default"}) {
			t.Fatalf("%+v %v", z, err)
		}
		r, err := RGWRealmList().Decode(rgwFixture(t, rel, "realm_list"))
		if err != nil || r.DefaultID != "" || r.Names == nil || len(r.Names) != 0 {
			t.Errorf("no realm is an empty list, not null: %+v %v", r, err)
		}
		g, err := RGWZonegroupList().Decode(rgwFixture(t, rel, "zonegroup_list"))
		if err != nil || len(g.Names) != 1 {
			t.Errorf("%+v %v", g, err)
		}
	})
	if _, err := RGWZoneList().Decode([]byte(`{"default_info":"x"}`)); err == nil {
		t.Error("a zone list without zones decoded")
	}
	if _, err := RGWZoneList().Decode([]byte(`{"zones":null}`)); err != nil {
		t.Errorf("null zones: %v", err)
	}
}

func TestRGWBucketListDecode(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		l, err := RGWBucketList().Decode(rgwFixture(t, rel, "bucket_list"))
		if err != nil || !slices.Contains(l, "acme/photos") || len(l) != 10 {
			t.Fatalf("%v %v", l, err)
		}
		if l, err := RGWBucketList().Decode([]byte(`[]`)); err != nil || l == nil || len(l) != 0 {
			t.Errorf("an empty list: %v %v", l, err)
		}
	})
}

func statsOf(t *testing.T, rel, name string) *RGWBucketStats {
	t.Helper()
	c, err := RGWBucketStatsOf(BucketRef{Bucket: "x"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.Decode(rgwFixture(t, rel, "bucket_stats."+name))
	if err != nil {
		t.Fatalf("%s %s: %v", rel, name, err)
	}
	return v
}

func TestRGWBucketStatsDecode(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		a := statsOf(t, rel, "alpha")
		bytes, objects, indexed := a.Objects()
		if a.Owner != "alice" || bytes != 5120 || objects != 3 || !indexed || a.IndexEntries() != 5 || a.NumShards == nil || *a.NumShards != 11 || a.Versioning != "off" {
			t.Errorf("%+v", a)
		}
		if a.Quota.Enabled || a.Quota.MaxSize != -1 || a.Quota.MaxObjects != -1 {
			t.Errorf("quota -1 is no limit: %+v", a.Quota)
		}
		// A tenant's bucket: the tenant is a field, the owner is tenant$user.
		p := statsOf(t, rel, "acme_photos")
		if p.Tenant != "acme" || p.Bucket != "photos" || p.Owner != "acme$bob" {
			t.Errorf("tenant %+v", p)
		}
		if b, _, _ := p.Objects(); b != 2*1024*1024*1024*1024 {
			t.Errorf("a size over 32 bits: %d", b)
		}
		if v := statsOf(t, rel, "versioned"); v.Versioning != "enabled" || v.ObjectLock {
			t.Errorf("versioned %+v", v)
		}
		if v := statsOf(t, rel, "locked"); !v.ObjectLock || v.Versioning != "enabled" {
			t.Errorf("locked %+v", v)
		}
		if v := statsOf(t, rel, "suspended"); v.Versioning != "suspended" {
			t.Errorf("suspended %+v", v)
		}
		q := statsOf(t, rel, "quota")
		if !q.Quota.Enabled || q.Quota.MaxSize != 1000 || q.Quota.MaxObjects != 50 {
			t.Errorf("quota %+v", q.Quota)
		}
		// Bytes beyond 2^53 are exact.
		if b, _, _ := statsOf(t, rel, "huge").Objects(); b != 9007199254740993 {
			t.Errorf("a size beyond float precision: %d", b)
		}
		// An indexless bucket has no usage and no shards: nil, not zero.
		il := statsOf(t, rel, "indexless")
		if _, _, indexed := il.Objects(); indexed || il.NumShards != nil || il.IndexType != "Indexless" || il.IndexEntries() != 0 {
			t.Errorf("indexless %+v", il)
		}
		if r := statsOf(t, rel, "resharding"); (rel == "tentacle") != (r.ReshardStatus == "InProgress") {
			t.Errorf("reshard status %q", r.ReshardStatus)
		}
	})
}

func TestRGWBucketStatsRefusesWhatItDoesNotUnderstand(t *testing.T) {
	c, _ := RGWBucketStatsOf(BucketRef{Bucket: "x"})
	for name, in := range map[string]string{
		"no versioning":   `{"bucket":"x","id":"i"}`,
		"odd versioning":  `{"bucket":"x","id":"i","versioning":"on"}`,
		"no id":           `{"bucket":"x","versioning":"off"}`,
		"no bucket":       `{"id":"i","versioning":"off"}`,
		"negative size":   `{"bucket":"x","id":"i","versioning":"off","usage":{"rgw.main":{"size":-1}}}`,
		"text for shards": `{"bucket":"x","id":"i","versioning":"off","num_shards":"11"}`,
		"array":           `[]`,
	} {
		if _, err := c.Decode([]byte(in)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRGWBucketCommandsNameATenantBucketByPath(t *testing.T) {
	for _, tc := range []struct {
		ref  BucketRef
		want string
	}{{BucketRef{Bucket: "photos"}, "photos"}, {BucketRef{Tenant: "acme", Bucket: "photos"}, "acme/photos"}} {
		s, err := RGWBucketStatsOf(tc.ref)
		if err != nil {
			t.Fatal(err)
		}
		p, err := RGWBucketPolicyOf(tc.ref)
		if err != nil {
			t.Fatal(err)
		}
		for _, argv := range [][]string{s.Argv().Words(), p.Argv().Words()} {
			i := slices.Index(argv, "--bucket")
			if i < 0 || argv[i+1] != tc.want || slices.Contains(argv, "--tenant") {
				t.Errorf("%v: radosgw-admin refuses --tenant without --uid, and takes tenant/bucket", argv)
			}
		}
	}
}

func TestRGWLimitCheckDecode(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		l, err := RGWBucketLimitCheck().Decode(rgwFixture(t, rel, "bucket_limit_check"))
		if err != nil || len(l) != 3 || l[1].UserID != "acme$bob" || l[1].Buckets[0].Tenant != "acme" || l[0].Buckets[1].FillStatus != "OVER 292%" || l[2].Buckets == nil {
			t.Fatalf("%+v %v", l, err)
		}
	})
}

func TestRGWReshardAndUsersDecode(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		l, err := RGWReshardList().Decode(rgwFixture(t, rel, "reshard_list"))
		if err != nil || len(l) != 1 || l[0].Bucket != "quota" || l[0].OldShards != 11 || l[0].NewShards != 23 || (l[0].Initiator != "") != (rel == "tentacle") {
			t.Errorf("%+v %v", l, err)
		}
		if l, err := RGWReshardList().Decode([]byte(`[]`)); err != nil || l == nil {
			t.Errorf("an empty queue: %v %v", l, err)
		}
		u, err := RGWUserList().Decode(rgwFixture(t, rel, "user_list"))
		if err != nil || !slices.Equal(u, []string{"alice", "acme$bob", "carol"}) {
			t.Errorf("%v %v", u, err)
		}
		c, _ := RGWUserStatsOf(UserRef{ID: "alice"})
		s, err := c.Decode(rgwFixture(t, rel, "user_stats"))
		if err != nil || s.Stats.Size != 5120 || s.Stats.NumObjects != 3 || s.LastSync == "" {
			t.Errorf("%+v %v", s, err)
		}
	})
}

func policyOf(t *testing.T, rel, name string) *RGWPolicy {
	t.Helper()
	c, _ := RGWBucketPolicyOf(BucketRef{Bucket: "alpha"})
	v, err := c.Decode(rgwFixture(t, rel, "policy."+name))
	if err != nil {
		t.Fatalf("%s %s: %v", rel, name, err)
	}
	return v
}

func TestRGWPolicyDecode(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		if p := policyOf(t, rel, "private"); len(p.GroupGrants) != 0 || p.GroupGrants == nil {
			t.Errorf("private: %+v", p)
		}
		if p := policyOf(t, rel, "public"); p.Grant(ACLGroupAllUsers) != 1 || !ReadsOrWrites(p.Grant(ACLGroupAllUsers)) || p.GroupGrants[0].Permission != "read" {
			t.Errorf("public: %+v", p)
		}
		if p := policyOf(t, rel, "auth"); ReadsOrWrites(p.Grant(ACLGroupAllUsers)) || !ReadsOrWrites(p.Grant(ACLGroupAuthenticatedUsers)) {
			t.Errorf("authenticated: %+v", p)
		}
		// Reading the ACL itself is not reading the objects.
		if p := policyOf(t, rel, "acponly"); ReadsOrWrites(p.Grant(ACLGroupAllUsers)) {
			t.Errorf("read_acp only: %+v", p)
		}
	})
	// Ceph 20 writes a group in the grant map only for a group grant, and an ACL whose group map is empty still shows it.
	c, _ := RGWBucketPolicyOf(BucketRef{Bucket: "alpha"})
	p, err := c.Decode([]byte(`{"acl":{"acl_user_map":[],"acl_group_map":[],"grant_map":[{"id":"","grant":{"type":{"type":2},"group":1,"permission":{"flags":2}}}]},"owner":{}}`))
	if err != nil || p.Grant(ACLGroupAllUsers) != 2 || p.GroupGrants[0].Permission != "write" {
		t.Errorf("grant map only: %+v %v", p, err)
	}
	if _, err := c.Decode([]byte(`{"owner":{}}`)); err == nil {
		t.Error("a policy without acl decoded")
	}
}

func instanceOf(t *testing.T, rel, name string) *RGWBucketInstance {
	t.Helper()
	c, _ := RGWBucketInstanceOf(BucketRef{Bucket: "alpha"}, "abc.1")
	v, err := c.Decode(rgwFixture(t, rel, "instance."+name))
	if err != nil {
		t.Fatalf("%s %s: %v", rel, name, err)
	}
	return v
}

func TestRGWBucketInstanceKeepsTwoAttributes(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		v := instanceOf(t, rel, "public")
		if v.Flags != 34 || len(v.Attrs) != 1 || v.Attrs[0].Key != "user.rgw.iam-policy" {
			t.Errorf("%+v", v)
		}
		for _, a := range instanceOf(t, rel, "pabpublic").Attrs {
			if a.Key != "user.rgw.iam-policy" && a.Key != "user.rgw.public-access" {
				t.Errorf("attribute %q was kept", a.Key)
			}
		}
		if v := instanceOf(t, rel, "none"); len(v.Attrs) != 0 || v.Attrs == nil {
			t.Errorf("no policy: %+v", v)
		}
	})
}

func TestRGWPolicyVerdicts(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		for name, want := range map[string]PolicyVerdict{
			"none": PolicyNone, "public": PolicyPublic, "star": PolicyPublic, "condition": PolicyUnknown, "deny": PolicyUnknown,
			"private": PolicyNotPublic, "pab": PolicyNone,
		} {
			got, err := instanceOf(t, rel, name).Policy()
			if err != nil || got != want {
				t.Errorf("%s: %s %v, want %s", name, got, err, want)
			}
		}
	})
	for name, text := range map[string]string{
		"not json":      `{`,
		"no statement":  `{"Version":"2012-10-17"}`,
		"not principal": `{"Statement":[{"Effect":"Allow","NotPrincipal":"x"}]}`,
		"odd effect":    `{"Statement":[{"Effect":"Maybe","Principal":"*"}]}`,
		"statement str": `{"Statement":"x"}`,
	} {
		if v := judgePolicy([]byte(text)); v != PolicyUnknown {
			t.Errorf("%s: %s", name, v)
		}
	}
	if v := judgePolicy([]byte(`{"Statement":{"Effect":"Allow","Principal":{"AWS":"*"}}}`)); v != PolicyPublic {
		t.Errorf("a single statement object: %s", v)
	}
	if v := judgePolicy([]byte(`{"Statement":[{"Effect":"Allow","Principal":{"Service":"x"}}]}`)); v != PolicyNotPublic {
		t.Errorf("a service principal: %s", v)
	}
	// Policy text that is not base64 is an error, not "no policy".
	bad := &RGWBucketInstance{Attrs: []RGWAttr{{Key: attrPolicy, Value: "!!"}}}
	if v, err := bad.Policy(); err == nil || v != PolicyUnknown {
		t.Errorf("%s %v", v, err)
	}
}

func TestRGWPublicAccessBlock(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		pab, ok, err := instanceOf(t, rel, "pab").PublicAccess()
		if err != nil || !ok || pab.BlockPublicAcls || !pab.IgnorePublicAcls || pab.BlockPublicPolicy || !pab.RestrictPublicBuckets {
			t.Errorf("%+v %v %v", pab, ok, err)
		}
		if _, ok, err := instanceOf(t, rel, "none").PublicAccess(); ok || err != nil {
			t.Errorf("none: %v %v", ok, err)
		}
	})
	for _, v := range []string{"AQE=", "AgEEAAAAAAAA", ""} {
		b := &RGWBucketInstance{Attrs: []RGWAttr{{Key: attrPublicAccess, Value: v}}}
		if _, _, err := b.PublicAccess(); err == nil {
			t.Errorf("%q decoded", v)
		}
	}
}

// No decoder keeps a key: whatever Ceph printed in the places of the fixtures, no decoded value holds it.
func TestRGWDecodersDropKeys(t *testing.T) {
	forReleases(t, func(t *testing.T, rel string) {
		b, _ := RGWBucketStatsOf(BucketRef{Bucket: "x"})
		u, _ := RGWUserStatsOf(UserRef{ID: "alice"})
		i, _ := RGWBucketInstanceOf(BucketRef{Bucket: "alpha"}, "abc.1")
		p, _ := RGWBucketPolicyOf(BucketRef{Bucket: "alpha"})
		for name, c := range map[string]AnyCommand{"bucket_stats.alpha": b, "user_stats": u, "instance.public": i, "instance.pabpublic": i,
			"instance.none": i, "policy.public": p, "policy.auth": p, "bucket_list": RGWBucketList(), "user_list": RGWUserList(),
			"bucket_limit_check": RGWBucketLimitCheck(), "reshard_list": RGWReshardList(), "zone_list": RGWZoneList()} {
			raw := rgwFixture(t, rel, name)
			v, err := c.DecodeAny(raw)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			text := strings.ToLower(dump(v))
			for _, secret := range []string{FakeAccessKey, FakeSecretKey, base64.StdEncoding.EncodeToString([]byte(FakeSecretKey)), base64.StdEncoding.EncodeToString([]byte(FakeAccessKey))} {
				if strings.Contains(text, strings.ToLower(secret)) {
					t.Errorf("%s: a key reached the decoded value: %s", name, text)
				}
			}
		}
	})
}

func dump(v any) string { return fmt.Sprintf("%+v", v) }
