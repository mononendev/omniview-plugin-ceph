package plugin

import (
	"context"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/rgwread"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// The RGW backend of the explorer: the read actions storage-buckets, storage-bucket and storage-s3-users. Each reads
// through the session's rgwread.Reader (at the pace of the connection: at most 30 commands a minute together with rbd,
// one at a time; cached for 60 seconds), puts what
// it read in the store that the kinds serve, and answers with the state of the part: a part that is off, denied, missing
// a program, without a gateway or empty is told as such and never as an error.
const (
	actionStorageBuckets = "storage_buckets"
	actionStorageBucket  = "storage_bucket"
	actionStorageUsers   = "storage_s3_users"

	// bucketPage is how many buckets one answer holds: a bucket record is about 400 bytes, and an answer may hold 512 KiB.
	bucketPage = 200
)

// bucketsOutput is the answer of storage-buckets: a page of the matching buckets.
type bucketsOutput struct {
	storage.BucketList
	// Total is the number of buckets that match, NextCursor the id after which the next page starts ("" at the end).
	Total      int    `json:"total"`
	NextCursor string `json:"next_cursor"`
	// Pending is how many buckets of this page have no stats yet, and with a search also those whose owner is not
	// known yet: ask again, a few are read each time.
	Pending int `json:"pending"`
	// OwnersUnknown is how many buckets of the gateway have no known owner yet (their stats are not read, and no
	// `bucket limit check` named it): a search by owner cannot have found them.
	OwnersUnknown int `json:"owners_unknown"`
}

// bucketOutput is the answer of storage-bucket.
type bucketOutput struct {
	Part   storage.Part    `json:"part"`
	Bucket *storage.Bucket `json:"bucket,omitempty"`
	// PublicWhy says what proves, or keeps from proving, the bucket's Public.
	PublicWhy string `json:"public_why"`
}

// usersOutput is the answer of storage-s3-users.
type usersOutput struct {
	storage.UserList
	Total int `json:"total"`
	// Pending is how many users have no stats yet: ask again, a few are read each time.
	Pending int `json:"pending"`
}

func storageDescriptor(id, label, icon, description string, params *sdkaction.Schema, output reflect.Type) sdkaction.Descriptor {
	return sdkaction.Descriptor{
		ID: id, Label: label, Icon: icon, Scope: sdkaction.ScopeConnection, Effect: sdkaction.EffectRead, Idempotent: true,
		Description: description, ParamsSchema: params, OutputSchema: actionSchemaOf(output),
		Presentation: &sdkaction.Presentation{Palette: new(false), Agent: new(true)},
	}
}

// rgwActionDescriptors are the read actions of the object gateway.
func rgwActionDescriptors() []sdkaction.Descriptor {
	return []sdkaction.Descriptor{
		storageDescriptor(actionStorageBuckets, "List S3 buckets", "database",
			"Lists the buckets of the object gateway, read-only, with owner, size, quota, versioning, index shards and whether each is public. A bucket is public only when its ACL or policy proves it; otherwise public is unknown, and the bucket's own answer says why. Sizes are read a few buckets at a time (pending counts those not read yet): ask again. At most 2,000 buckets are listed. Never a key, and never the content of a bucket.",
			&sdkaction.Schema{
				Properties: map[string]sdkaction.SchemaProperty{
					"again":  againParam,
					"search": {Type: sdkaction.SchemaString, Description: "Only buckets whose name, tenant or owner contains this text."},
					"cursor": {Type: sdkaction.SchemaString, Description: "The next_cursor of the previous answer: the page after it."},
				},
				AdditionalProperties: new(false),
			}, reflect.TypeFor[bucketsOutput]()),
		storageDescriptor(actionStorageBucket, "Show S3 bucket", "database",
			"Reads one bucket of the object gateway, read-only. It also says why the bucket is public, or why that is not known.",
			&sdkaction.Schema{
				Properties: map[string]sdkaction.SchemaProperty{
					"again":  againParam,
					"tenant": {Type: sdkaction.SchemaString, Description: "The tenant of the bucket; empty or left out for none."},
					"bucket": {Type: sdkaction.SchemaString, Description: "The name of the bucket.", MinLength: new(uint64(1))},
				},
				Required:             []string{"bucket"},
				AdditionalProperties: new(false),
			}, reflect.TypeFor[bucketOutput]()),
		storageDescriptor(actionStorageUsers, "List S3 users", "users",
			"Lists the S3 users of the object gateway, read-only, with tenant, number of buckets and stored use. It needs the extra cephx right to read the user records, which the README explains; without it the answer says denied. Never a key, a display name or a quota: only the key-printing user info gives them, and it is never run.",
			&sdkaction.Schema{Properties: map[string]sdkaction.SchemaProperty{"again": againParam}, AdditionalProperties: new(false)}, reflect.TypeFor[usersOutput]()),
	}
}

// rgwReader returns the reader of the session, made on first use.
func rgwReader(s *session, snap *cluster.Snapshot) (*rgwread.Reader, error) {
	r, err := s.storage.readerOf(cephcmd.ProgramRGW, cephcmd.Release(snap.Release.Major), func(pace *cephcmd.Pace) io.Closer {
		var opts []rgwread.Option
		if storageClock.now != nil {
			opts = append(opts, rgwread.WithClock(storageClock.now))
		}
		return rgwread.New(s.runner, cephcmd.Release(snap.Release.Major), pace, opts...)
	})
	if err != nil {
		return nil, err
	}
	reader, ok := r.(*rgwread.Reader)
	if !ok {
		return nil, errors.New("the object gateway reader is of another kind")
	}
	return reader, nil
}

// rgwRelease says why radosgw-admin is not run on the release of the cluster, "" when it is (cephcmd.RGWRelease).
func rgwRelease(snap *cluster.Snapshot) string {
	if snap.Release.Mixed {
		return "The daemons of the cluster run more than one Ceph release: the S3 part waits for the end of the upgrade, for radosgw-admin is run only with the options of one release."
	}
	return cephcmd.RGWRelease(cephcmd.Release(snap.Release.Major))
}

// rgwBinary proves that the radosgw-admin on the node is of the release of the cluster: its options are those of that
// release. A program of another release, or one whose release cannot be read, runs no command of the cluster.
func rgwBinary(ctx context.Context, reader *rgwread.Reader, snap *cluster.Snapshot) (storage.Part, bool) {
	if !rgwread.HasGateway(snap) {
		// No gateway: Gateway says so, and no command runs at all.
		return storage.Part{}, true
	}
	b, err := reader.Binary(ctx)
	if err != nil {
		p := rgwread.PartOf(err, "The version of radosgw-admin", false)
		if p.State == storage.StateOK || p.State == storage.StateDenied {
			p.State = storage.StateFailed
		}
		return p, false
	}
	if want := cephcmd.Release(snap.Release.Major); b.Major != want {
		return storage.Part{State: storage.StateUnsupported, Reason: "The gateway tool installed where the commands run is of release " + b.Version + ", the cluster runs release " + strconv.Itoa(int(want)) + " of Ceph. Its commands carry the options of one release, so none is run until the two agree: install the gateway tool of the cluster's release there."}, false
	}
	return storage.Part{}, true
}

func offPart(reason string) storage.Part {
	return storage.Part{State: storage.StateOff, Reason: reason}
}

// runRGWAction runs a read action of the object gateway; handled is false for an action that is not one of them.
func (p *provider) runRGWAction(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, bool, error) {
	switch req.Action {
	case actionStorageBuckets, actionStorageBucket, actionStorageUsers:
	default:
		return resource.Value{}, false, nil
	}
	var v resource.Value
	var err error
	switch req.Action {
	case actionStorageBuckets:
		v, err = s.storageBuckets(ctx, req.Input)
	case actionStorageBucket:
		v, err = s.storageBucket(ctx, req.Input)
	default:
		v, err = s.storageUsers(ctx, req.Input)
	}
	return v, true, err
}

func (s *session) storageBuckets(ctx context.Context, input resource.Value) (resource.Value, error) {
	params, err := parameters(input, "search", "cursor")
	if err != nil {
		return resource.Value{}, err
	}
	search, err := textParam(params, "search", false, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	cursor, err := textParam(params, "cursor", false, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	out := bucketsOutput{BucketList: storage.BucketList{Buckets: []storage.Bucket{}, Gateway: storage.Gateway{Realms: []string{}, Zonegroups: []string{}, Zones: []string{}}}}
	if off := storageOff(s, cephcmd.ProgramRGW); off != "" {
		out.Part = offPart(off)
		s.storage.putList(typeS3Bucket, nil, out.Part)
		return answer(out)
	}
	if why := rgwRelease(snap); why != "" {
		out.Part = storage.Part{State: storage.StateUnsupported, Reason: why}
		s.storage.putList(typeS3Bucket, nil, out.Part)
		return answer(out)
	}
	reader, err := rgwReader(s, snap)
	if err != nil {
		return resource.Value{}, err
	}
	if part, ok := rgwBinary(ctx, reader, snap); !ok {
		out.Part = part
		s.storage.putList(typeS3Bucket, nil, out.Part)
		return answer(out)
	}
	out.Gateway = reader.Gateway(ctx, snap)
	if !out.Gateway.Present {
		out.Part = out.Gateway.Part
		s.storage.putList(typeS3Bucket, nil, out.Part)
		return answer(out)
	}
	list := reader.Buckets(ctx)
	matching := func(l storage.BucketList) []storage.Bucket {
		var m []storage.Bucket
		for _, b := range l.Buckets {
			if search == "" || containsFold(string(b.ID), search) || containsFold(b.Owner, search) {
				m = append(m, b)
			}
		}
		return m
	}
	match := matching(list)
	start := 0
	if cursor != "" {
		start, _ = slices.BinarySearchFunc(match, cursor, func(b storage.Bucket, id string) int { return strings.Compare(string(b.ID), id) })
		if start < len(match) && string(match[start].ID) == cursor {
			start++
		}
	}
	end := min(start+bucketPage, len(match))
	if list.Part.State == storage.StateOK || list.Part.State == storage.StatePartial {
		var want []storage.BucketID
		for _, b := range match[start:end] {
			if b.Readable && !b.StatsRead {
				want = append(want, b.ID)
			}
		}
		if search != "" {
			// A bucket whose owner is not known yet may be the owner's: its stats are read too, after the page.
			for _, b := range list.Buckets {
				if b.Readable && b.Owner == "" && !b.StatsRead {
					want = append(want, b.ID)
				}
			}
		}
		if reader.Details(ctx, want, rgwread.Round) > 0 {
			list = reader.Buckets(ctx)
			match = matching(list)
		}
	}
	end = min(start+bucketPage, len(match))
	if start > end {
		start = end
	}
	out.Part, out.Total = list.Part, len(match)
	out.Buckets = append([]storage.Bucket{}, match[start:end]...)
	for _, b := range out.Buckets {
		if b.Readable && !b.StatsRead {
			out.Pending++
		}
	}
	for _, b := range list.Buckets {
		if b.Readable && b.Owner == "" {
			out.OwnersUnknown++
			if search != "" && !slices.ContainsFunc(out.Buckets, func(x storage.Bucket) bool { return x.ID == b.ID }) {
				out.Pending++
			}
		}
	}
	if end < len(match) {
		out.NextCursor = string(match[end-1].ID)
	}
	entries := make([]entry, 0, len(list.Buckets))
	for _, b := range list.Buckets {
		e, err := jsonEntry(string(b.ID), b.Name, b)
		if err != nil {
			return resource.Value{}, err
		}
		entries = append(entries, e)
	}
	s.storage.putList(typeS3Bucket, entries, list.Part)
	return answer(out)
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

func (s *session) storageBucket(ctx context.Context, input resource.Value) (resource.Value, error) {
	params, err := parameters(input, "tenant", "bucket")
	if err != nil {
		return resource.Value{}, err
	}
	tenant, err := textParam(params, "tenant", false, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	name, err := textParam(params, "bucket", true, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	ref, err := cephcmd.NewBucketRef(tenant, name)
	if err != nil {
		return resource.Value{}, invalidInput("bucket", "Not a bucket or tenant name that the plugin puts in a command.")
	}
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	if off := storageOff(s, cephcmd.ProgramRGW); off != "" {
		return answer(bucketOutput{Part: offPart(off)})
	}
	if why := rgwRelease(snap); why != "" {
		return answer(bucketOutput{Part: storage.Part{State: storage.StateUnsupported, Reason: why}})
	}
	reader, err := rgwReader(s, snap)
	if err != nil {
		return resource.Value{}, err
	}
	if part, ok := rgwBinary(rgwread.Opened(ctx), reader, snap); !ok {
		return answer(bucketOutput{Part: part})
	}
	gw := reader.Gateway(rgwread.Opened(ctx), snap)
	if !gw.Present {
		return answer(bucketOutput{Part: gw.Part})
	}
	d, err := reader.Bucket(ctx, ref)
	if err != nil {
		if errors.Is(err, cephcmd.ErrNotFound) {
			s.storage.remove(typeS3Bucket, string(bucketID(ref.Tenant, ref.Bucket)))
			return resource.Value{}, resource.NewError("NOT_FOUND", "The gateway has no bucket of that name.")
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return resource.Value{}, err
		}
		return answer(bucketOutput{Part: rgwread.PartOf(err, "The bucket", false)})
	}
	if e, err := jsonEntry(string(d.Bucket.ID), d.Bucket.Name, d.Bucket); err == nil {
		s.storage.putOne(typeS3Bucket, e)
	}
	return answer(bucketOutput{Part: storage.Part{State: storage.StateOK}, Bucket: &d.Bucket, PublicWhy: d.PublicWhy})
}

func (s *session) storageUsers(ctx context.Context, input resource.Value) (resource.Value, error) {
	if _, err := parameters(input); err != nil {
		return resource.Value{}, err
	}
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	out := usersOutput{UserList: storage.UserList{Users: []storage.S3User{}}}
	if off := storageOff(s, cephcmd.ProgramRGW); off != "" {
		out.Part = offPart(off)
		s.storage.putList(typeS3User, nil, out.Part)
		return answer(out)
	}
	if why := rgwRelease(snap); why != "" {
		out.Part = storage.Part{State: storage.StateUnsupported, Reason: why}
		s.storage.putList(typeS3User, nil, out.Part)
		return answer(out)
	}
	reader, err := rgwReader(s, snap)
	if err != nil {
		return resource.Value{}, err
	}
	if part, ok := rgwBinary(ctx, reader, snap); !ok {
		out.Part = part
		s.storage.putList(typeS3User, nil, out.Part)
		return answer(out)
	}
	if gw := reader.Gateway(ctx, snap); !gw.Present {
		out.Part = gw.Part
		s.storage.putList(typeS3User, nil, out.Part)
		return answer(out)
	}
	list := reader.Users(ctx)
	if list.Part.State == storage.StateOK || list.Part.State == storage.StatePartial {
		var want []string
		for _, u := range list.Users {
			if !u.StatsRead && !strings.HasPrefix(u.ID, "unreadable:") {
				want = append(want, rgwread.UserKey(u.Tenant, u.ID))
			}
		}
		if reader.UserStats(ctx, want, rgwread.Round) > 0 {
			list = reader.Users(ctx)
		}
	}
	out.UserList, out.Total = list, len(list.Users)
	for _, u := range list.Users {
		if !u.StatsRead && !strings.HasPrefix(u.ID, "unreadable:") {
			out.Pending++
		}
	}
	entries := make([]entry, 0, len(list.Users))
	for _, u := range list.Users {
		e, err := jsonEntry(rgwread.UserKey(u.Tenant, u.ID), u.ID, u)
		if err != nil {
			return resource.Value{}, err
		}
		entries = append(entries, e)
	}
	s.storage.putList(typeS3User, entries, list.Part)
	return answer(out)
}
