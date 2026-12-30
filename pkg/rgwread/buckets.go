package rgwread

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// The shard limits of radosgw-admin's own `bucket limit check`, at their defaults (rgw_safe_max_objects_per_shard,
// rgw_shard_warning_threshold). A cluster that changed them is judged by the defaults.
const (
	safeObjectsPerShard = 102400
	warnPercent         = 90
)

// Detail is one bucket as bucket stats, the ACL and the bucket instance give it, and why Public is what it is.
type Detail struct {
	Bucket storage.Bucket
	// PublicWhy says in words what proves, or keeps from proving, Public.
	PublicWhy string
}

// splitBucket reads an entry of `bucket list`: "bucket" or "tenant/bucket".
func splitBucket(raw string) (cephcmd.BucketRef, bool) {
	tenant, name := "", raw
	if t, n, ok := strings.Cut(raw, "/"); ok {
		tenant, name = t, n
	}
	ref, err := cephcmd.NewBucketRef(tenant, name)
	return ref, err == nil
}

func bucketID(tenant, name string) storage.BucketID {
	if tenant == "" {
		return storage.BucketID(name)
	}
	return storage.BucketID(tenant + "/" + name)
}

// unreadable is the record of a name that the plugin does not put in a command: a stable id and no part of the name.
func unreadable(raw string) storage.Bucket {
	h := fnv.New32a()
	h.Write([]byte(raw))
	return storage.Bucket{ID: storage.BucketID(fmt.Sprintf("unreadable:%08x", h.Sum32())), Name: "(name not readable by the plugin)", Public: "unknown"}
}

type bucketNames struct {
	names []string
	total int
}

// Buckets lists the buckets: names, tenants and what the details cache holds. The details of the rest are read by
// Details. It stops at MaxBuckets and says so.
func (r *Reader) Buckets(ctx context.Context) storage.BucketList {
	out := storage.BucketList{Buckets: []storage.Bucket{}}
	listed, at, err := cached(ctx, r, "buckets", func(ctx context.Context) (*bucketNames, error) {
		names, err := run(ctx, r, cephcmd.RGWBucketList())
		if err != nil {
			return nil, err
		}
		slices.Sort(names)
		names = slices.Compact(names)
		return &bucketNames{names: names, total: len(names)}, nil
	})
	if err != nil {
		out.Part = PartOf(err, "The bucket list", false)
		return out
	}
	out.Part = storage.Part{State: storage.StateOK, ReadAt: stamp(at)}
	var notes []string
	names := listed.names
	r.prune("bucket/", func(id string) bool {
		_, ok := slices.BinarySearch(listed.names, strings.TrimPrefix(id, "bucket/"))
		return ok
	})
	if len(names) > MaxBuckets {
		notes = append(notes, fmt.Sprintf("The gateway has %d buckets; the first %d by name are listed.", len(names), MaxBuckets))
		names = names[:MaxBuckets]
	}
	queued, rerr := r.reshards(ctx)
	if rerr != nil {
		notes = append(notes, PartOf(rerr, "The reshard queue", false).Reason+" Buckets that wait for a reshard are not marked.")
	}
	var bad, failed, deleted int
	// The owners that an earlier `bucket limit check` named, for the buckets whose stats are not read yet.
	own := r.knownOwners()
	for _, raw := range names {
		ref, ok := splitBucket(raw)
		if !ok {
			bad++
			out.Buckets = append(out.Buckets, unreadable(raw))
			continue
		}
		b := storage.Bucket{ID: bucketID(ref.Tenant, ref.Bucket), Name: ref.Bucket, Tenant: ref.Tenant, Readable: true, Public: "unknown", Quota: storage.Quota{Fill: -1}}
		if r.goneSince(string(b.ID), at) {
			// Deleted after the list was read: it leaves the list until a newer list names it again.
			deleted++
			continue
		}
		if d, k, derr := r.knownDetail(ref); k != unknown {
			switch {
			case derr != nil:
				failed++
			default:
				b = d.Bucket
			}
		}
		if b.Owner == "" && own != nil {
			b.Owner = own.owner[b.ID]
		}
		if queued[b.ID] && b.Reshard == "" {
			b.Reshard = "queued"
		}
		out.Buckets = append(out.Buckets, b)
	}
	slices.SortFunc(out.Buckets, func(a, b storage.Bucket) int { return strings.Compare(string(a.ID), string(b.ID)) })
	if bad > 0 {
		notes = append(notes, counted(bad, "name is", "names are")+" not readable by the plugin: listed without details.")
	}
	if failed > 0 {
		notes = append(notes, "The details of "+counted(failed, "bucket", "buckets")+" could not be read.")
	}
	if deleted > 0 {
		notes = append(notes, counted(deleted, "bucket was", "buckets were")+" deleted after the list was read and "+pick(deleted, "is", "are")+" left out.")
	}
	if len(out.Buckets) == 0 {
		notes = append(notes, "The gateway has no buckets.")
	}
	if len(notes) > 0 {
		out.Part.Reason = strings.Join(notes, " ")
		if len(names) > 0 && (bad > 0 || failed > 0 || rerr != nil || listed.total > MaxBuckets) {
			out.Part.State = storage.StatePartial
		}
	}
	return out
}

// reshards is the set of buckets in the reshard queue.
func (r *Reader) reshards(ctx context.Context) (map[storage.BucketID]bool, error) {
	v, _, err := cached(ctx, r, "reshards", func(ctx context.Context) (map[storage.BucketID]bool, error) {
		list, err := run(ctx, r, cephcmd.RGWReshardList())
		if err != nil {
			return nil, err
		}
		set := map[storage.BucketID]bool{}
		for _, e := range list {
			set[bucketID(e.Tenant, e.Bucket)] = true
		}
		return set, nil
	})
	return v, err
}

func detailKey(ref cephcmd.BucketRef) string {
	return "bucket/" + string(bucketID(ref.Tenant, ref.Bucket))
}

// How well the cache knows an entry: not at all, from an answer older than CacheTTL (shown, and read again when there
// is room), or from a recent answer or recent failure. A page of 200 buckets takes longer to read than CacheTTL at 30
// commands a minute, so an old answer is shown until a new one replaces it.
type known int

const (
	unknown known = iota
	stale
	fresh
)

// knownEntry returns what the cache holds for a key without reading.
func (r *Reader) knownEntry(key string) (val any, k known, err error) {
	r.mu.Lock()
	f := r.cache[key]
	r.mu.Unlock()
	if f == nil {
		return nil, unknown, nil
	}
	select {
	case <-f.done:
	default:
		return nil, unknown, nil
	}
	old := r.now().Sub(f.at) >= CacheTTL
	switch {
	case f.err != nil && r.now().Sub(f.at) >= FailureTTL:
		return nil, unknown, nil
	case f.err == nil && old:
		return f.val, stale, nil
	}
	return f.val, fresh, f.err
}

func (r *Reader) knownDetail(ref cephcmd.BucketRef) (Detail, known, error) {
	v, k, err := r.knownEntry(detailKey(ref))
	d, _ := v.(Detail)
	return d, k, err
}

// Details reads the details of the buckets in ids that the cache does not hold, then those it holds from an old answer,
// at most max of them, in the order given. It returns how many commands' worth it read; a bucket that fails is remembered for FailureTTL.
func (r *Reader) Details(ctx context.Context, ids []storage.BucketID, max int) (read int) {
	var old []cephcmd.BucketRef
	var fresh []cephcmd.BucketRef
	for _, id := range ids {
		tenant, name := "", string(id)
		if t, n, ok := strings.Cut(string(id), "/"); ok {
			tenant, name = t, n
		}
		ref, err := cephcmd.NewBucketRef(tenant, name)
		if err != nil {
			continue
		}
		switch _, k, _ := r.knownDetail(ref); k {
		case unknown:
			fresh = append(fresh, ref)
		case stale:
			old = append(old, ref)
		}
	}
	for _, ref := range append(fresh, old...) {
		if read >= max || ctx.Err() != nil {
			return read
		}
		_, _ = r.bucket(ctx, ref)
		read++
	}
	return read
}

// Bucket reads one bucket: bucket stats, then its ACL and its bucket instance. A failure of stats is the error; a
// failure of the other two leaves Public unknown and says why.
func (r *Reader) Bucket(ctx context.Context, ref cephcmd.BucketRef) (Detail, error) {
	return r.bucket(Opened(ctx), ref)
}

// bucket reads one bucket at the pace class of ctx: Bucket for an opened one, Details for the rows of a list.
func (r *Reader) bucket(ctx context.Context, ref cephcmd.BucketRef) (Detail, error) {
	d, _, err := cached(ctx, r, detailKey(ref), func(ctx context.Context) (Detail, error) { return r.readBucket(ctx, ref) })
	if errors.Is(err, cephcmd.ErrNotFound) {
		r.forget(string(bucketID(ref.Tenant, ref.Bucket)))
	}
	return d, err
}

func (r *Reader) readBucket(ctx context.Context, ref cephcmd.BucketRef) (Detail, error) {
	sc, err := cephcmd.RGWBucketStatsOf(ref)
	if err != nil {
		return Detail{}, &Failure{Command: cephcmd.CmdRGWBucketStats, Kind: cephcmd.KindFailed}
	}
	st, err := run(ctx, r, sc)
	if err != nil {
		return Detail{}, err
	}
	b := storage.Bucket{
		ID: bucketID(ref.Tenant, ref.Bucket), Name: ref.Bucket, Tenant: ref.Tenant, Owner: storage.Shown(st.Owner), Readable: true, StatsRead: true,
		Created: created(st.Created), Placement: st.PlacementRule, Zonegroup: st.Zonegroup, Versioning: st.Versioning, ObjectLock: st.ObjectLock,
	}
	bytes, objects, indexed := st.Objects()
	b.SizeKnown = indexed
	if indexed {
		b.Bytes, b.Objects = bytes, objects
	}
	b.Quota = quota(st.Quota, bytes, objects, indexed)
	switch {
	case !indexed && st.IndexType == "Indexless":
		b.FillStatus = "indexless"
	case !indexed:
		b.FillStatus = "no local index"
	default:
		if st.NumShards != nil {
			b.Shards = *st.NumShards
		}
		b.FillStatus = fill(st.IndexEntries(), b.Shards)
	}
	switch st.ReshardStatus {
	case "InProgress", "InLogrecord":
		b.Reshard = "in-progress"
	}
	if b.Reshard == "" && strings.HasPrefix(b.FillStatus, "OVER") {
		b.Reshard = "needed"
	}
	d := Detail{Bucket: b}
	d.Bucket.Public, d.PublicWhy = r.public(ctx, ref, st.ID)
	return d, nil
}

// created drops the time of a bucket that has none (radosgw-admin writes the epoch).
func created(s string) string {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Year() < 1980 {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// quota carries the quota and how full it is. A limit below 0 is none; a quota that is not enabled is not applied,
// so it has no fill. A limit of 0 with something stored is full.
func quota(q cephcmd.RGWQuota, bytes, objects uint64, indexed bool) storage.Quota {
	out := storage.Quota{Enabled: q.Enabled, MaxBytes: q.MaxSize, MaxObjects: q.MaxObjects, Fill: -1}
	if !q.Enabled || !indexed {
		return out
	}
	share := func(used uint64, limit int64) float64 {
		switch {
		case limit < 0:
			return -1
		case limit == 0:
			if used > 0 {
				return 1
			}
			return 0
		}
		return float64(used) / float64(limit)
	}
	out.Fill = max(share(bytes, q.MaxSize), share(objects, q.MaxObjects))
	return out
}

// fill is `bucket limit check`'s fill status: "OK", "WARN n%" or "OVER n%" of the objects a shard may hold.
func fill(entries, shards uint64) string {
	per := entries
	if shards > 0 {
		per = entries / shards
	}
	pct := per * 100 / safeObjectsPerShard
	switch {
	case pct > 100:
		return "OVER " + strconv.FormatUint(pct, 10) + "%"
	case pct >= warnPercent:
		return "WARN " + strconv.FormatUint(pct, 10) + "%"
	}
	return "OK"
}

// public reads the ACL and the bucket instance of a bucket and decides Public: "acl" or "policy" only when one of them
// proves it, "no" only when both were read and neither shows a way in, "authenticated" when only every authenticated
// user of the gateway has one, and "unknown" otherwise.
func (r *Reader) public(ctx context.Context, ref cephcmd.BucketRef, instanceID string) (string, string) {
	var acl *cephcmd.RGWPolicy
	var aclErr, instErr error
	if c, err := cephcmd.RGWBucketPolicyOf(ref); err != nil {
		aclErr = err
	} else {
		acl, aclErr = run(ctx, r, c)
	}
	verdict, pab, hasPAB := cephcmd.PolicyUnknown, cephcmd.PublicAccessBlock{}, false
	if c, err := cephcmd.RGWBucketInstanceOf(ref, instanceID); err != nil {
		instErr = err
	} else {
		var inst *cephcmd.RGWBucketInstance
		if inst, instErr = run(ctx, r, c); instErr == nil {
			if verdict, instErr = inst.Policy(); instErr == nil {
				pab, hasPAB, instErr = inst.PublicAccess()
			}
		}
	}
	var why []string
	if aclErr != nil {
		why = append(why, "the ACL could not be read: "+kindWords(aclErr))
	}
	if instErr != nil {
		why = append(why, "the bucket policy could not be read: "+kindWords(instErr))
	}
	uncertain := false
	way := func(group int) (in, rewrite bool) {
		if aclErr != nil {
			return false, false
		}
		bits := acl.Grant(group)
		return cephcmd.ReadsOrWrites(bits) || cephcmd.RewritesACL(bits), !cephcmd.ReadsOrWrites(bits) && cephcmd.RewritesACL(bits)
	}
	aclPublic, publicRewrite := way(cephcmd.ACLGroupAllUsers)
	aclAuth, authRewrite := way(cephcmd.ACLGroupAuthenticatedUsers)
	polPublic := instErr == nil && verdict == cephcmd.PolicyPublic
	if hasPAB && aclPublic && pab.IgnorePublicAcls {
		why = append(why, "the ACL grants everybody access, but the public access block says to ignore public ACLs")
		aclPublic, uncertain = false, true
	}
	if hasPAB && polPublic && pab.RestrictPublicBuckets {
		uncertain = true
		why = append(why, "the policy allows everybody, but the public access block restricts public buckets")
		polPublic, verdict = false, cephcmd.PolicyUnknown
	}
	switch {
	case aclPublic && publicRewrite:
		return "acl", "The ACL lets everybody rewrite the ACL (WRITE_ACP): anyone can grant itself access."
	case aclPublic:
		return "acl", "The ACL grants all users access."
	case polPublic:
		return "policy", "The bucket policy allows every principal, without a condition."
	}
	if instErr == nil && verdict == cephcmd.PolicyUnknown {
		why = append(why, "the bucket policy has a condition, a Deny or a form the plugin does not judge")
	}
	if aclErr != nil || instErr != nil || verdict == cephcmd.PolicyUnknown || uncertain {
		return "unknown", "Not known: " + strings.Join(why, "; ") + "."
	}
	if aclAuth && authRewrite {
		return "authenticated", "The ACL lets every authenticated user of the gateway rewrite the ACL (WRITE_ACP): any of them can grant itself, or the world, access."
	}
	if aclAuth {
		return "authenticated", "The ACL grants every authenticated user of the gateway access; the world is not granted it."
	}
	if aclErr == nil && (cephcmd.ReadsACL(acl.Grant(cephcmd.ACLGroupAllUsers)) || cephcmd.ReadsACL(acl.Grant(cephcmd.ACLGroupAuthenticatedUsers))) {
		return "no", "Not public by the bucket: the ACL lets everybody, or every user of the gateway, read the ACL itself (READ_ACP), but not the objects or the bucket. The ACLs of single objects are not read."
	}
	return "no", "Not public by the bucket: neither the bucket ACL nor the bucket policy lets everybody in. The ACLs of single objects are not read."
}

func kindWords(err error) string {
	var f *Failure
	if !errors.As(err, &f) {
		return "stopped"
	}
	switch f.Kind {
	case cephcmd.KindDenied:
		return "denied by cephx"
	case cephcmd.KindNotFound:
		return "not found"
	case cephcmd.KindMalformed:
		return "output not understood"
	case cephcmd.KindUnavailable:
		return "no answer in time"
	}
	return strings.ToLower(f.Kind.String())
}
