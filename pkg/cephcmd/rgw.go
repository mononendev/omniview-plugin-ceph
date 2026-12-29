package cephcmd

import (
	"encoding/json"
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

// RGWNames is `realm list`, `zonegroup list` or `zone list`: the names and the default.
type RGWNames struct {
	Default string
	Names   []string
}

func decodeNames(field string) func([]byte) (*RGWNames, error) {
	return func(b []byte) (*RGWNames, error) {
		var raw map[string]json.RawMessage
		if err := unmarshal(b, &raw, ""); err != nil {
			return nil, err
		}
		out := &RGWNames{Names: []string{}}
		if d, ok := raw["default_info"]; ok {
			if err := unmarshal(d, &out.Default, "default_info"); err != nil {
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

// RGWBucketStats is `radosgw-admin bucket stats --bucket` of one bucket.
type RGWBucketStats struct {
	Bucket        string              `json:"bucket"`
	Tenant        string              `json:"tenant"`
	Zonegroup     string              `json:"zonegroup"`
	PlacementRule string              `json:"placement_rule"`
	ID            string              `json:"id"`
	Marker        string              `json:"marker"`
	IndexType     string              `json:"index_type"`
	NumShards     uint64              `json:"num_shards"`
	Owner         string              `json:"owner"`
	Created       string              `json:"creation_time"`
	Modified      string              `json:"mtime"`
	Versioning    string              `json:"versioning"`
	ObjectLock    bool                `json:"object_lock_enabled"`
	Usage         map[string]RGWUsage `json:"usage"`
	Quota         RGWQuota            `json:"bucket_quota"`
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
	return newToolCmd(CmdRGWBucketStats, decodeObject[RGWBucketStats], args...), nil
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
	Time       string `json:"time"`
	Tenant     string `json:"tenant"`
	Bucket     string `json:"bucket_name"`
	BucketID   string `json:"bucket_id"`
	OldShards  uint64 `json:"old_num_shards"`
	NewShards  uint64 `json:"tentative_new_num_shards"`
	InstanceID string `json:"new_instance_id"`
}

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

// RGWBucketInstance is `radosgw-admin metadata get bucket.instance:…`: the flags of the bucket (versioning, object
// lock) and its policy attribute. Attributes other than bucketAttrs are dropped while decoding.
type RGWBucketInstance struct {
	Flags uint64
	Attrs []RGWAttr
}

// bucketAttrs are the attributes of a bucket instance the plugin keeps.
var bucketAttrs = []string{"user.rgw.iam-policy", "user.rgw.object-lock"}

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
		for _, keep := range bucketAttrs {
			if a.Key == keep {
				out.Attrs = append(out.Attrs, a)
			}
		}
	}
	return out, nil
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

// RGWGrant is one grant of a bucket ACL to a group (1 all users, 2 authenticated users).
type RGWGrant struct {
	Group      int    `json:"group"`
	Permission string `json:"permission"`
}

// RGWPolicy is the ACL of a bucket from `radosgw-admin policy`: only the grants to groups, which make it public.
type RGWPolicy struct {
	GroupGrants []RGWGrant
}

func decodePolicy(b []byte) (*RGWPolicy, error) {
	var raw struct {
		ACL *struct {
			GroupMap []struct {
				Group int `json:"group"`
				ACL   int `json:"acl"`
			} `json:"acl_group_map"`
		} `json:"acl"`
	}
	if err := unmarshal(b, &raw, ""); err != nil {
		return nil, err
	}
	if raw.ACL == nil {
		return nil, perr("acl", "missing")
	}
	out := &RGWPolicy{GroupGrants: []RGWGrant{}}
	for _, g := range raw.ACL.GroupMap {
		out.GroupGrants = append(out.GroupGrants, RGWGrant{Group: g.Group, Permission: aclWords(g.ACL)})
	}
	return out, nil
}

// aclWords names the permission bits of an RGW ACL grant.
func aclWords(bits int) string {
	switch {
	case bits&0xf == 0xf:
		return "full-control"
	case bits&0x2 != 0 && bits&0x1 != 0:
		return "read-write"
	case bits&0x2 != 0:
		return "write"
	case bits&0x1 != 0:
		return "read"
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
