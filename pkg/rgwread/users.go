package rgwread

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// splitUser reads an entry of `user list`: "user" or "tenant$user".
func splitUser(raw string) (cephcmd.UserRef, bool) {
	tenant, id := "", raw
	if t, u, ok := strings.Cut(raw, "$"); ok {
		tenant, id = t, u
	}
	ref, err := cephcmd.NewUserRef(tenant, id)
	return ref, err == nil
}

func UserKey(tenant, id string) string {
	if tenant == "" {
		return id
	}
	return tenant + "$" + id
}

func userKey(raw string) string { return "user/" + raw }

type userNames struct {
	names []string
	total int
}

// Users lists the S3 users with the number of buckets each has, when the right to read the user records is there.
// Without it the part is denied and no list is made. The stored use of a user is read by UserStats.
func (r *Reader) Users(ctx context.Context) storage.UserList {
	out := storage.UserList{Users: []storage.S3User{}}
	listed, at, err := cached(ctx, r, "users", func(ctx context.Context) (*userNames, error) {
		names, err := run(ctx, r, cephcmd.RGWUserList())
		if err != nil {
			return nil, err
		}
		slices.Sort(names)
		names = slices.Compact(names)
		return &userNames{names: names, total: len(names)}, nil
	})
	if err != nil {
		out.Part = PartOf(err, "The user list", true)
		return out
	}
	out.Part = storage.Part{State: storage.StateOK, ReadAt: stamp(at)}
	var notes []string
	names := listed.names
	r.prune("user/", func(k string) bool {
		_, ok := slices.BinarySearch(listed.names, strings.TrimPrefix(k, "user/"))
		return ok
	})
	if len(names) > MaxUsers {
		notes = append(notes, fmt.Sprintf("The gateway has %d users; the first %d by name are listed.", len(names), MaxUsers))
		names = names[:MaxUsers]
	}
	counts, cerr := r.bucketCounts(ctx)
	if cerr != nil {
		notes = append(notes, PartOf(cerr, "The count of buckets", true).Reason)
	}
	var bad int
	for _, raw := range names {
		ref, ok := splitUser(raw)
		if !ok {
			bad++
			h := fnv.New32a()
			h.Write([]byte(raw))
			out.Users = append(out.Users, storage.S3User{ID: fmt.Sprintf("unreadable:%08x", h.Sum32()), Buckets: -1})
			continue
		}
		u := storage.S3User{ID: ref.ID, Tenant: ref.Tenant, Buckets: -1}
		if n, ok := counts[raw]; ok {
			u.Buckets = n
		}
		if s, k, serr := r.knownUserStats(raw); k != unknown && serr == nil && s != nil {
			u.StatsRead, u.Bytes, u.Objects, u.LastSync = true, s.Stats.Size, s.Stats.NumObjects, s.LastSync
		}
		out.Users = append(out.Users, u)
	}
	if bad > 0 {
		notes = append(notes, counted(bad, "user id is", "user ids are")+" not readable by the plugin: listed without details.")
	}
	if len(out.Users) == 0 {
		notes = append(notes, "The gateway has no users.")
	}
	if len(notes) > 0 {
		out.Part.Reason = strings.Join(notes, " ")
		if len(names) > 0 && (bad > 0 || cerr != nil || listed.total > MaxUsers) {
			out.Part.State = storage.StatePartial
		}
	}
	return out
}

// bucketCounts counts the buckets of each user by `bucket limit check`, which skips a bucket without an index and one
// that cannot be loaded.
func (r *Reader) bucketCounts(ctx context.Context) (map[string]int, error) {
	v, _, err := cached(ctx, r, "limit", func(ctx context.Context) (map[string]int, error) {
		list, err := run(ctx, r, cephcmd.RGWBucketLimitCheck())
		if err != nil {
			return nil, err
		}
		counts := make(map[string]int, len(list))
		for _, u := range list {
			counts[u.UserID] += len(u.Buckets)
		}
		return counts, nil
	})
	return v, err
}

func (r *Reader) knownUserStats(raw string) (*cephcmd.RGWUserStats, known, error) {
	v, k, err := r.knownEntry(userKey(raw))
	s, _ := v.(*cephcmd.RGWUserStats)
	return s, k, err
}

// UserStats reads the stored use of the users in ids (as `user list` names them) that the cache does not hold, at most
// max of them. It never syncs the stats: they are what the gateway recorded at LastSync.
func (r *Reader) UserStats(ctx context.Context, ids []string, max int) (read int) {
	var fresh, old []string
	for _, raw := range ids {
		if _, ok := splitUser(raw); !ok {
			continue
		}
		switch _, k, _ := r.knownUserStats(raw); k {
		case unknown:
			fresh = append(fresh, raw)
		case stale:
			old = append(old, raw)
		}
	}
	for _, raw := range append(fresh, old...) {
		if read >= max || ctx.Err() != nil {
			return read
		}
		ref, _ := splitUser(raw)
		_, _, _ = cached(ctx, r, userKey(raw), func(ctx context.Context) (*cephcmd.RGWUserStats, error) {
			c, err := cephcmd.RGWUserStatsOf(ref)
			if err != nil {
				return nil, &Failure{Command: cephcmd.CmdRGWUserStats, Kind: cephcmd.KindFailed}
			}
			return run(ctx, r, c)
		})
		read++
	}
	return read
}
