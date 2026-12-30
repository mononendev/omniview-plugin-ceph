package cephcmd

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
)

// The radosgw-admin part of the tool table: constructors and the reports they decode. No entry prints a key: `user
// info`, `metadata get user:…`, `key`, `caps`, `subuser` and `role` are not in the table, and the runners refuse them.

// BucketRef names a bucket and its tenant ("" for none). Only NewBucketRef makes a valid one.
type BucketRef struct {
	Tenant string
	Bucket string
}

// NewBucketRef checks a bucket and a tenant read from the cluster.
func NewBucketRef(tenant, bucket string) (BucketRef, error) {
	if !ValidParam(ParamBucket, bucket) || (tenant != "" && !ValidParam(ParamTenant, tenant)) {
		return BucketRef{}, &Error{Command: CmdRGWBucketStats, Kind: KindFailed, Detail: "the bucket or tenant name is not one the plugin puts in a command"}
	}
	return BucketRef{Tenant: tenant, Bucket: bucket}, nil
}

// UserRef names an S3 user and its tenant ("" for none). Only NewUserRef makes a valid one.
type UserRef struct {
	Tenant string
	ID     string
}

// NewUserRef checks a user id and a tenant read from the cluster.
func NewUserRef(tenant, id string) (UserRef, error) {
	if !ValidParam(ParamUID, id) || (tenant != "" && !ValidParam(ParamTenant, tenant)) {
		return UserRef{}, &Error{Command: CmdRGWUserStats, Kind: KindFailed, Detail: "the user or tenant name is not one the plugin puts in a command"}
	}
	return UserRef{Tenant: tenant, ID: id}, nil
}

// RGWNames is `realm list`, `zonegroup list` or `zone list`: the names, and the id (not the name) of the default,
// "" when none is set. The list does not say which name the default id belongs to.
type RGWNames struct {
	DefaultID string
	Names     []string
}

func decodeNames(field string) func([]byte) (*RGWNames, error) {
	return func(b []byte) (*RGWNames, error) {
		var raw map[string]json.RawMessage
		if err := unmarshal(b, &raw, ""); err != nil {
			return nil, err
		}
		out := &RGWNames{Names: []string{}}
		if d, ok := raw["default_info"]; ok {
			if err := unmarshal(d, &out.DefaultID, "default_info"); err != nil {
				return nil, err
			}
		}
		list, ok := raw[field]
		if !ok {
			return nil, perr(field, "missing")
		}
		if err := unmarshal(list, &out.Names, field); err != nil {
			return nil, err
		}
		if out.Names == nil {
			out.Names = []string{}
		}
		return out, nil
	}
}

// RGWRealmList builds `radosgw-admin realm list`.
func RGWRealmList() Command[*RGWNames] { return newToolCmd(CmdRGWRealmList, decodeNames("realms")) }

// RGWZonegroupList builds `radosgw-admin zonegroup list`.
func RGWZonegroupList() Command[*RGWNames] {
	return newToolCmd(CmdRGWZonegroupList, decodeNames("zonegroups"))
}

// RGWZoneList builds `radosgw-admin zone list`. `zone get` is not in the table: it prints the system key of a
// multisite zone.
func RGWZoneList() Command[*RGWNames] { return newToolCmd(CmdRGWZoneList, decodeNames("zones")) }

// RGWBucketList builds `radosgw-admin bucket list`: the names, "tenant/bucket" for a bucket of a tenant.
func RGWBucketList() Command[[]string] { return newToolCmd(CmdRGWBucketList, decodeList[string]) }

// RGWUsage is one category of the usage of a bucket ("rgw.main", "rgw.multimeta").
type RGWUsage struct {
	Size       uint64 `json:"size"`
	SizeActual uint64 `json:"size_actual"`
	NumObjects uint64 `json:"num_objects"`
}

// RGWQuota is a quota of a bucket. A negative maximum is no limit.
type RGWQuota struct {
	Enabled    bool  `json:"enabled"`
	CheckOnRaw bool  `json:"check_on_raw"`
	MaxSize    int64 `json:"max_size"`
	MaxObjects int64 `json:"max_objects"`
}

// RGWBucketStats is `radosgw-admin bucket stats --bucket` of one bucket. Ceph 18 to 20 write the same fields, except
// reshard_status (20), suspended and index_generation (19, 20). Usage and NumShards are absent for a bucket without a
// local index (indexless, or in another zone group): Usage is then nil and NumShards nil, which is not zero.
type RGWBucketStats struct {
	Bucket        string              `json:"bucket"`
	Tenant        string              `json:"tenant"`
	Zonegroup     string              `json:"zonegroup"`
	PlacementRule string              `json:"placement_rule"`
	ID            string              `json:"id"`
	Marker        string              `json:"marker"`
	IndexType     string              `json:"index_type"`
	NumShards     *uint64             `json:"num_shards"`
	Owner         string              `json:"owner"`
	Created       string              `json:"creation_time"`
	Modified      string              `json:"mtime"`
	Versioning    string              `json:"versioning"`
	ObjectLock    bool                `json:"object_lock_enabled"`
	Suspended     bool                `json:"suspended"`
	ReshardStatus string              `json:"reshard_status"`
	Usage         map[string]RGWUsage `json:"usage"`
	Quota         RGWQuota            `json:"bucket_quota"`
}

func decodeBucketStats(b []byte) (*RGWBucketStats, error) {
	v, err := decodeObject[RGWBucketStats](b)
	if err != nil {
		return nil, err
	}
	if v.Bucket == "" {
		return nil, perr("bucket", "missing")
	}
	if v.ID == "" {
		return nil, perr("id", "missing")
	}
	switch v.Versioning {
	case "off", "enabled", "suspended":
	default:
		return nil, perr("versioning", "not off, enabled or suspended")
	}
	return v, nil
}

// Objects is the number of S3 objects (category rgw.main), Bytes their logical size. Indexed says whether the usage
// was read at all.
func (s *RGWBucketStats) Objects() (bytes, objects uint64, indexed bool) {
	if s.Usage == nil {
		return 0, 0, false
	}
	m := s.Usage["rgw.main"]
	return m.Size, m.NumObjects, true
}

// IndexEntries is every entry of the index: the objects and the multipart uploads' parts, which is what the shard
// limit counts.
func (s *RGWBucketStats) IndexEntries() uint64 {
	var n uint64
	for _, u := range s.Usage {
		n += u.NumObjects
	}
	return n
}

// bucketKey is the bucket as `--bucket` names it: "<tenant>/<bucket>" for a bucket of a tenant (radosgw-admin refuses
// --tenant without --uid).
func (b BucketRef) bucketKey() string {
	if b.Tenant == "" {
		return b.Bucket
	}
	return b.Tenant + "/" + b.Bucket
}

// RGWBucketStatsOf builds `radosgw-admin bucket stats --bucket [<tenant>/]<bucket>`.
func RGWBucketStatsOf(b BucketRef) (Command[*RGWBucketStats], error) {
	args, err := optionArgs(CmdRGWBucketStats, b.bucketKey())
	if err != nil {
		return Command[*RGWBucketStats]{}, err
	}
	return newToolCmd(CmdRGWBucketStats, decodeBucketStats, args...), nil
}

// RGWLimitBucket is one bucket of `bucket limit check`: how full its index shards are.
type RGWLimitBucket struct {
	Bucket          string `json:"bucket"`
	Tenant          string `json:"tenant"`
	NumObjects      uint64 `json:"num_objects"`
	NumShards       uint64 `json:"num_shards"`
	ObjectsPerShard uint64 `json:"objects_per_shard"`
	FillStatus      string `json:"fill_status"`
}

// RGWLimitUser is one user of `bucket limit check`.
type RGWLimitUser struct {
	UserID  string           `json:"user_id"`
	Buckets []RGWLimitBucket `json:"buckets"`
}

// RGWBucketLimitCheck builds `radosgw-admin bucket limit check`.
func RGWBucketLimitCheck() Command[[]RGWLimitUser] {
	return newToolCmd(CmdRGWBucketLimitCheck, decodeList[RGWLimitUser])
}

// RGWReshard is one queued reshard of `reshard list`.
type RGWReshard struct {
	Time      string `json:"time"`
	Tenant    string `json:"tenant"`
	Bucket    string `json:"bucket_name"`
	BucketID  string `json:"bucket_id"`
	OldShards uint64 `json:"old_num_shards"`
	NewShards uint64 `json:"tentative_new_num_shards"`
	// Initiator is who queued it (dynamic, admin): Ceph 20 only.
	Initiator string `json:"initiator"`
}

// RGWReshardMax is how many entries `reshard list` gives at most (it stops at 1,000 without saying so): a list of that
// length may be cut.
const RGWReshardMax = 1000

// RGWReshardList builds `radosgw-admin reshard list`.
func RGWReshardList() Command[[]RGWReshard] {
	return newToolCmd(CmdRGWReshardList, decodeList[RGWReshard])
}

// RGWUserList builds `radosgw-admin user list`: the ids, "tenant$id" for a user of a tenant. It prints no key.
func RGWUserList() Command[[]string] { return newToolCmd(CmdRGWUserList, decodeList[string]) }

// RGWUserStats is `radosgw-admin user stats --uid`: the stored totals, without a sync.
type RGWUserStats struct {
	Stats      RGWUsage `json:"stats"`
	LastSync   string   `json:"last_stats_sync"`
	LastUpdate string   `json:"last_stats_update"`
}

// RGWUserStatsOf builds `radosgw-admin user stats --uid <id> [--tenant <t>]`, never with --sync-stats (a write).
func RGWUserStatsOf(u UserRef) (Command[*RGWUserStats], error) {
	args, err := optionArgs(CmdRGWUserStats, u.ID, u.Tenant)
	if err != nil {
		return Command[*RGWUserStats]{}, err
	}
	return newToolCmd(CmdRGWUserStats, decodeObject[RGWUserStats], args...), nil
}

// RGWAttr is one attribute of a bucket instance; Value is base64 as radosgw-admin writes it.
type RGWAttr struct {
	Key   string `json:"key"`
	Value string `json:"val"`
}

// RGWBucketInstance is `radosgw-admin metadata get bucket.instance:…`: the flags of the bucket and the two attributes
// that tell whether it is public: the bucket policy and the public access block. Every other attribute is dropped
// while decoding.
type RGWBucketInstance struct {
	Flags uint64
	Attrs []RGWAttr
}

// The attributes of a bucket instance the plugin keeps (RGW_ATTR_IAM_POLICY, RGW_ATTR_PUBLIC_ACCESS).
const (
	attrPolicy       = "user.rgw.iam-policy"
	attrPublicAccess = "user.rgw.public-access"
)

var bucketAttrs = []string{attrPolicy, attrPublicAccess}

func decodeBucketInstance(b []byte) (*RGWBucketInstance, error) {
	var raw struct {
		Data *struct {
			BucketInfo struct {
				Flags uint64 `json:"flags"`
			} `json:"bucket_info"`
			Attrs []RGWAttr `json:"attrs"`
		} `json:"data"`
	}
	if err := unmarshal(b, &raw, ""); err != nil {
		return nil, err
	}
	if raw.Data == nil {
		return nil, perr("data", "missing")
	}
	out := &RGWBucketInstance{Flags: raw.Data.BucketInfo.Flags, Attrs: []RGWAttr{}}
	for _, a := range raw.Data.Attrs {
		if slices.Contains(bucketAttrs, a.Key) {
			out.Attrs = append(out.Attrs, a)
		}
	}
	return out, nil
}

func (b *RGWBucketInstance) attr(key string) ([]byte, bool, error) {
	for _, a := range b.Attrs {
		if a.Key == key {
			v, err := base64.StdEncoding.DecodeString(a.Value)
			if err != nil {
				return nil, true, perr("attrs."+key, "not base64")
			}
			return v, true, nil
		}
	}
	return nil, false, nil
}

// PublicAccessBlock is the public access block of a bucket (S3 PutPublicAccessBlock).
type PublicAccessBlock struct {
	BlockPublicAcls, IgnorePublicAcls, BlockPublicPolicy, RestrictPublicBuckets bool
}

// PublicAccess decodes the attribute: a 6 byte header (version, compat, length) and four booleans. ok is false when the
// bucket has none.
func (b *RGWBucketInstance) PublicAccess() (pab PublicAccessBlock, ok bool, err error) {
	v, ok, err := b.attr(attrPublicAccess)
	if !ok || err != nil {
		return pab, false, err
	}
	if len(v) < 10 || v[0] != 1 || int(binary.LittleEndian.Uint32(v[2:6])) < 4 {
		return pab, true, perr("attrs."+attrPublicAccess, "not the version 1 encoding")
	}
	return PublicAccessBlock{v[6] != 0, v[7] != 0, v[8] != 0, v[9] != 0}, true, nil
}

// PolicyVerdict says what a bucket policy shows about public access.
type PolicyVerdict string

// The verdicts. Only PolicyPublic is proof; PolicyUnknown is a policy the plugin cannot judge.
const (
	// PolicyNone: the bucket has no policy.
	PolicyNone PolicyVerdict = "none"
	// PolicyPublic: an Allow statement for every principal, without a condition, and no Deny statement.
	PolicyPublic PolicyVerdict = "public"
	// PolicyNotPublic: statements, and none of them allows every principal.
	PolicyNotPublic PolicyVerdict = "not-public"
	// PolicyUnknown: a condition, a Deny or a NotPrincipal could change who gets in, or the text is not understood.
	PolicyUnknown PolicyVerdict = "unknown"
)

// Policy judges the bucket policy. An error is a policy attribute that cannot be decoded.
func (b *RGWBucketInstance) Policy() (PolicyVerdict, error) {
	v, ok, err := b.attr(attrPolicy)
	if err != nil {
		return PolicyUnknown, err
	}
	if !ok || len(v) == 0 {
		return PolicyNone, nil
	}
	return judgePolicy(v), nil
}

func judgePolicy(text []byte) PolicyVerdict {
	var doc struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if err := json.Unmarshal(text, &doc); err != nil || len(doc.Statement) == 0 {
		return PolicyUnknown
	}
	var stmts []struct {
		Effect       string          `json:"Effect"`
		Principal    json.RawMessage `json:"Principal"`
		NotPrincipal json.RawMessage `json:"NotPrincipal"`
		Condition    json.RawMessage `json:"Condition"`
	}
	if doc.Statement[0] == '{' {
		doc.Statement = append(append([]byte{'['}, doc.Statement...), ']')
	}
	if err := json.Unmarshal(doc.Statement, &stmts); err != nil {
		return PolicyUnknown
	}
	var allowAll, deny, limited bool
	for _, st := range stmts {
		if len(st.NotPrincipal) > 0 {
			return PolicyUnknown
		}
		switch st.Effect {
		case "Deny":
			deny = true
			continue
		case "Allow":
		default:
			return PolicyUnknown
		}
		if !principalIsAll(st.Principal) {
			continue
		}
		if len(st.Condition) > 0 && string(st.Condition) != "null" && string(st.Condition) != "{}" {
			limited = true
			continue
		}
		allowAll = true
	}
	switch {
	case allowAll && !deny:
		return PolicyPublic
	case allowAll || limited:
		return PolicyUnknown
	}
	return PolicyNotPublic
}

// principalIsAll: "*", {"AWS": "*"} or {"AWS": [..., "*"]}.
func principalIsAll(raw json.RawMessage) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == "*"
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	aws, ok := m["AWS"]
	if !ok {
		return false
	}
	if json.Unmarshal(aws, &one) == nil {
		return one == "*"
	}
	var many []string
	return json.Unmarshal(aws, &many) == nil && slices.Contains(many, "*")
}

// RGWBucketInstanceOf builds `radosgw-admin metadata get bucket.instance:[<tenant>/]<bucket>:<id>`. The id is the
// "id" of bucket stats.
func RGWBucketInstanceOf(b BucketRef, id string) (Command[*RGWBucketInstance], error) {
	key := "bucket.instance:" + b.Bucket + ":" + id
	if b.Tenant != "" {
		key = "bucket.instance:" + b.Tenant + "/" + b.Bucket + ":" + id
	}
	args, err := optionArgs(CmdRGWBucketInstance, key)
	if err != nil {
		return Command[*RGWBucketInstance]{}, err
	}
	return newToolCmd(CmdRGWBucketInstance, decodeBucketInstance, args...), nil
}

// The groups of an ACL grant, and the permission bits (rgw_acl_types.h).
const (
	ACLGroupAllUsers           = 1
	ACLGroupAuthenticatedUsers = 2
	aclRead                    = 0x1
	aclWrite                   = 0x2
	aclReadACP                 = 0x4
	aclWriteACP                = 0x8
)

// RGWGrant is a grant of a bucket ACL to a group: Group 1 is everybody (anonymous too), 2 any authenticated user.
type RGWGrant struct {
	Group      int
	Bits       int
	Permission string
}

// RGWPolicy is the ACL of a bucket from `radosgw-admin policy`: only the grants to groups. Ceph 18 to 20 write the group
// map of the list; the grant map of 18 and 19 holds a group for every grant, that of 20 only for a group grant: both are
// read, and a group is as wide as the wider of the two says.
type RGWPolicy struct {
	GroupGrants []RGWGrant
}

// Grant returns the permission bits of a group, 0 without a grant.
func (p *RGWPolicy) Grant(group int) int {
	bits := 0
	for _, g := range p.GroupGrants {
		if g.Group == group {
			bits |= g.Bits
		}
	}
	return bits
}

// ReadsOrWrites says whether the grant lets its group read or write objects.
func ReadsOrWrites(bits int) bool { return bits&(aclRead|aclWrite) != 0 }

// ReadsACL says whether the grant lets its group read the ACL itself (READ_ACP): not a way in, but a grant.
func ReadsACL(bits int) bool { return bits&aclReadACP != 0 }

// RewritesACL says whether the grant lets its group rewrite the ACL (WRITE_ACP): it can then grant itself anything.
func RewritesACL(bits int) bool { return bits&aclWriteACP != 0 }

func decodePolicy(b []byte) (*RGWPolicy, error) {
	var raw struct {
		ACL *struct {
			GroupMap []struct {
				Group int `json:"group"`
				ACL   int `json:"acl"`
			} `json:"acl_group_map"`
			GrantMap []struct {
				Grant struct {
					Type struct {
						Type int `json:"type"`
					} `json:"type"`
					Group      int `json:"group"`
					Permission struct {
						Flags int `json:"flags"`
					} `json:"permission"`
				} `json:"grant"`
			} `json:"grant_map"`
		} `json:"acl"`
	}
	if err := unmarshal(b, &raw, ""); err != nil {
		return nil, err
	}
	if raw.ACL == nil {
		return nil, perr("acl", "missing")
	}
	bits := map[int]int{}
	for _, g := range raw.ACL.GroupMap {
		bits[g.Group] |= g.ACL
	}
	for _, e := range raw.ACL.GrantMap {
		// ACL_TYPE_GROUP is 2.
		if e.Grant.Type.Type == 2 && e.Grant.Group != 0 {
			bits[e.Grant.Group] |= e.Grant.Permission.Flags
		}
	}
	out := &RGWPolicy{GroupGrants: []RGWGrant{}}
	for _, group := range slices.Sorted(maps.Keys(bits)) {
		if group == 0 {
			continue
		}
		out.GroupGrants = append(out.GroupGrants, RGWGrant{Group: group, Bits: bits[group], Permission: aclWords(bits[group])})
	}
	return out, nil
}

// aclWords names the permission bits of an RGW ACL grant.
func aclWords(bits int) string {
	switch {
	case bits&0xf == 0xf:
		return "full-control"
	case bits&aclWrite != 0 && bits&aclRead != 0:
		return "read-write"
	case bits&aclWrite != 0:
		return "write"
	case bits&aclRead != 0:
		return "read"
	case bits&aclWriteACP != 0:
		return "write-acp"
	}
	return "acl"
}

// RGWBucketPolicyOf builds `radosgw-admin policy --bucket [<tenant>/]<bucket>`.
func RGWBucketPolicyOf(b BucketRef) (Command[*RGWPolicy], error) {
	args, err := optionArgs(CmdRGWBucketPolicy, b.bucketKey())
	if err != nil {
		return Command[*RGWPolicy]{}, err
	}
	return newToolCmd(CmdRGWBucketPolicy, decodePolicy, args...), nil
}

// RGWBinary is the release of the radosgw-admin on the node, from `radosgw-admin --version`.
type RGWBinary struct {
	// Version is the version, such as "19.2.9"; Major its release.
	Version string
	Major   Release
}

var versionLine = regexp.MustCompile(`^ceph version ((\d+)\.\d+\.\d+)\S* `)

// RGWVersion builds `radosgw-admin --version`, which prints one line of text whatever the format.
func RGWVersion() Command[*RGWBinary] {
	return newToolCmd(CmdRGWVersion, func(b []byte) (*RGWBinary, error) {
		m := versionLine.FindSubmatch(bytes.TrimSpace(b))
		if m == nil {
			return nil, perr("", "not a version line")
		}
		major, err := strconv.Atoi(string(m[2]))
		if err != nil {
			return nil, perr("", "not a version line")
		}
		return &RGWBinary{Version: string(m[1]), Major: Release(major)}, nil
	})
}
