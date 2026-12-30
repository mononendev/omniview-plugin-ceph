// Package storage holds the records of the storage explorer: the RBD images and the buckets and users of the object
// gateway, as the plugin serves them to its pages, its kinds and the read tools of agents. It reads nothing: the
// readers (pkg/rbdread, pkg/rgwread) fill the records, and the plugin serves them.
//
// A record never holds a key. A watcher's address is filled only when the connection has `sensitive: true`.
package storage

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// State says how a part of the explorer stands: each of rbd and radosgw-admin, and each list.
type State string

// The states, which a page shows apart.
const (
	// StateOff: the cluster file names no cephx user for the program (run.rbd_user, run.rgw_user).
	StateOff State = "off"
	// StateNotRead: nothing was read yet: a person has not opened the page.
	StateNotRead State = "not-read"
	// StateReading: the first read is on its way.
	StateReading State = "reading"
	// StateOK: read whole.
	StateOK State = "ok"
	// StatePartial: read, with some pools, namespaces or names left out; Reason says which and why.
	StatePartial State = "partial"
	// StateDenied: cephx refused the user.
	StateDenied State = "denied"
	// StateMissing: the program is not on the node or in the toolbox container.
	StateMissing State = "missing"
	// StateUnsupported: the release does not know the command.
	StateUnsupported State = "unsupported"
	// StateFailed: any other failure; Reason says it.
	StateFailed State = "failed"
	// StateNone: there is nothing of the kind in the cluster: no pool with the application rbd, no gateway.
	StateNone State = "none"
)

// Part is the state of one part with its reason in the plugin's words.
type Part struct {
	State  State  `json:"state"`
	Reason string `json:"reason"`
	// ReadAt is when the data was read, RFC 3339; empty before a read.
	ReadAt string `json:"read_at"`
}

// MeasureState says whether a number was measured.
type MeasureState string

// The states of a measure.
const (
	Measured    MeasureState = "measured"
	NotMeasured MeasureState = "not-measured"
)

// Measure is a number that is read only when that is cheap (the used bytes of an image: `rbd du` only with fast-diff).
type Measure struct {
	State MeasureState `json:"state"`
	Bytes uint64       `json:"bytes"`
	// Why it was not measured, in words for a person: "fast-diff is off: measuring would read every object".
	Why string `json:"why"`
}

// ImageID is the id of an image record: "<pool>/<image>" or "<pool>/<namespace>/<image>", the tail of the link key
// ceph.rbd.image ("<fsid>/" + ImageID).
type ImageID string

// Image is one RBD image.
type Image struct {
	ID        ImageID `json:"id"`
	Pool      string  `json:"pool"`
	Namespace string  `json:"namespace"`
	Name      string  `json:"name"`
	// ImageID is the id of the image in the cluster ("id" of rbd info), which survives a rename.
	ImageID string `json:"image_id"`
	// Readable is false for a name that `rbd ls` lists but that the plugin does not put in a command: only the name.
	Readable bool `json:"readable"`
	// HeaderRead is false until `rbd info` was read for this image (the list reads headers in bounded rounds).
	HeaderRead bool     `json:"header_read"`
	Size       uint64   `json:"size"`
	Used       Measure  `json:"used"`
	ObjectSize uint64   `json:"object_size"`
	Format     int      `json:"format"`
	Features   []string `json:"features"`
	Flags      []string `json:"flags"`
	DataPool   string   `json:"data_pool"`
	Created    string   `json:"created"`
	Modified   string   `json:"modified"`
	Snapshots  int      `json:"snapshots"`
	// NewestSnapshot is the time of the newest user snapshot, empty without one.
	NewestSnapshot string     `json:"newest_snapshot"`
	Parent         *ImageLink `json:"parent,omitempty"`
	// Children is filled for an opened image only; ChildrenRead says whether it was.
	Children     []ImageLink `json:"children"`
	ChildrenRead bool        `json:"children_read"`
	SnapshotList []Snapshot  `json:"snapshot_list"`
	// Watchers is filled for an opened image only (rbd status); WatchersRead says whether it was.
	Watchers     []Watcher  `json:"watchers"`
	WatchersRead bool       `json:"watchers_read"`
	Mirroring    *Mirroring `json:"mirroring,omitempty"`
	// LooksLike is the guess from the name: "proxmox-vm-disk", "proxmox-template-disk", "kubernetes-csi" or "".
	LooksLike string `json:"looks_like"`
	// Guest is the Proxmox VE guest id that the name names (vm-100-disk-0, base-9000-disk-0), 0 without one.
	Guest int `json:"guest"`
}

// ImageLink names another image: a parent or a clone.
type ImageLink struct {
	ID        ImageID `json:"id"`
	Pool      string  `json:"pool"`
	Namespace string  `json:"namespace"`
	Name      string  `json:"name"`
	Snapshot  string  `json:"snapshot"`
	// Readable: its names pass the checks of the plugin, so a page can open it.
	Readable bool `json:"readable"`
	// Trash: the linked image is in the trash.
	Trash bool `json:"trash"`
}

// Snapshot is one snapshot of an image.
type Snapshot struct {
	ID   uint64 `json:"id"`
	Name string `json:"name"`
	Size uint64 `json:"size"`
	// Kind is user, trash, group or mirror.
	Kind      string `json:"kind"`
	Protected bool   `json:"protected"`
	Created   string `json:"created"`
	// Used is the bytes only this snapshot holds, measured with fast-diff only.
	Used Measure `json:"used"`
}

// Watcher is one client that has the image open. Address is empty unless the connection has `sensitive: true`.
type Watcher struct {
	Client  string `json:"client"`
	Address string `json:"address"`
}

// Mirroring is the mirroring of an image when it is on.
type Mirroring struct {
	Mode    string `json:"mode"`
	State   string `json:"state"`
	Primary bool   `json:"primary"`
}

// TrashEntry is one image in the trash of a pool.
type TrashEntry struct {
	ID        string `json:"id"`
	Pool      string `json:"pool"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Source is user, mirroring, migration or removing.
	Source    string `json:"source"`
	DeletedAt string `json:"deleted_at"`
	// ExpiresAt is when it may be purged; empty when it may be at once.
	ExpiresAt string `json:"expires_at"`
}

// PoolImages are the totals of the images of one pool, for the pool page.
type PoolImages struct {
	Pool        string `json:"pool"`
	Namespaces  int    `json:"namespaces"`
	Images      int    `json:"images"`
	Provisioned uint64 `json:"provisioned"`
	// HeadersRead is how many images of Images the totals count.
	HeadersRead int `json:"headers_read"`
	// Trash counts the images in the trash, only when TrashRead: the trash of every namespace was read. Mirroring is
	// the worst health of the mirroring, only when MirroringRead.
	Trash         int          `json:"trash"`
	TrashRead     bool         `json:"trash_read"`
	Mirroring     string       `json:"mirroring"`
	MirroringRead bool         `json:"mirroring_read"`
	TrashList     []TrashEntry `json:"trash_list"`
	Part          Part         `json:"part"`
}

// ImageList is a page of images.
type ImageList struct {
	Part   Part         `json:"part"`
	Pools  []PoolImages `json:"pools"`
	Images []Image      `json:"images"`
	// Total is the number of images that match, NextCursor the id after which the next page starts ("" at the end).
	Total      int    `json:"total"`
	NextCursor string `json:"next_cursor"`
}

// Gateway says whether the cluster has an object gateway, and which realm, zone group and zone radosgw-admin reads.
type Gateway struct {
	Part Part `json:"part"`
	// Present: a gateway daemon is in the service map, or there are pools of the gateway.
	Present    bool     `json:"present"`
	Daemons    int      `json:"daemons"`
	Realms     []string `json:"realms"`
	Zonegroups []string `json:"zonegroups"`
	Zones      []string `json:"zones"`
	// Zone is the zone that radosgw-admin reads (the default zone).
	Zone string `json:"zone"`
}

// BucketID is the id of a bucket record: "<bucket>" or "<tenant>/<bucket>".
type BucketID string

// Quota is a quota and how full it is. A limit below 0 is no limit.
type Quota struct {
	Enabled    bool  `json:"enabled"`
	MaxBytes   int64 `json:"max_bytes"`
	MaxObjects int64 `json:"max_objects"`
	// Fill is the larger of the two shares in [0, 1+], -1 without a limit.
	Fill float64 `json:"fill"`
}

// Bucket is one bucket of the object gateway.
type Bucket struct {
	ID       BucketID `json:"id"`
	Name     string   `json:"name"`
	Tenant   string   `json:"tenant"`
	Owner    string   `json:"owner"`
	Readable bool     `json:"readable"`
	// StatsRead is false until bucket stats was read for this bucket.
	StatsRead bool `json:"stats_read"`
	// SizeKnown: the stats count the size and the objects. A bucket without an index here (indexless, or indexed in
	// another zone group) has none: its stats say 0 and 0, which measure nothing.
	SizeKnown  bool   `json:"size_known"`
	Bytes      uint64 `json:"bytes"`
	Objects    uint64 `json:"objects"`
	Quota      Quota  `json:"quota"`
	Created    string `json:"created"`
	Placement  string `json:"placement"`
	Zonegroup  string `json:"zonegroup"`
	Shards     uint64 `json:"shards"`
	FillStatus string `json:"fill_status"`
	// Reshard: "queued" when a reshard is queued, "needed" when the shards are over their limit, "" otherwise.
	Reshard string `json:"reshard"`
	// Versioning is off, enabled or suspended; ObjectLock is on; "" when not read.
	Versioning string `json:"versioning"`
	ObjectLock bool   `json:"object_lock"`
	// Public says how the bucket is public: "acl" (an ACL grant to all users: the world), "policy" (a policy with the
	// principal *), "authenticated" (a grant to authenticated users only: any user of the gateway, not the world),
	// "no", or "unknown" when it was not read.
	Public string `json:"public"`
}

// BucketList is the list of buckets.
type BucketList struct {
	Part    Part     `json:"part"`
	Gateway Gateway  `json:"gateway"`
	Buckets []Bucket `json:"buckets"`
}

// S3User is one user of the object gateway, without anything that only `user info` gives (display name, suspended,
// quota, keys): that command prints the keys and is never run.
type S3User struct {
	ID     string `json:"id"`
	Tenant string `json:"tenant"`
	// Buckets is the number of buckets the user owns, -1 when it is not known; BucketIDs are those buckets, from `bucket
	// limit check`, which leaves out a bucket without an index.
	Buckets   int        `json:"buckets"`
	BucketIDs []BucketID `json:"bucket_ids"`
	// StatsRead is false until user stats was read.
	StatsRead bool   `json:"stats_read"`
	Bytes     uint64 `json:"bytes"`
	Objects   uint64 `json:"objects"`
	LastSync  string `json:"last_sync"`
}

// UserList is the list of S3 users.
type UserList struct {
	Part  Part     `json:"part"`
	Users []S3User `json:"users"`
}

// Shown makes a name that the cluster gave safe to show: a control character or a character that changes the
// direction of text (which can make "gpj.exe" look like "exe.jpg") is written as \u{XXXX}, and a backslash as \\, so
// that two names are never shown alike. Names that the plugin puts in
// commands pass a strict check and need it not; owners and names that failed that check do.
func Shown(s string) string {
	clean := true
	for _, r := range s {
		if unsafeRune(r) || r == '\\' {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\\':
			// The escape character itself: so that the shown form of each name is its own.
			b.WriteString(`\\`)
			continue
		case unsafeRune(r):
			fmt.Fprintf(&b, `\u{%04X}`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func unsafeRune(r rune) bool {
	switch {
	case unicode.IsControl(r), r == utf8.RuneError:
		return true
	case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x200E, r == 0x200F, r == 0x061C:
		return true
	}
	return unicode.Is(unicode.Cf, r)
}

type againKey struct{}

// AgainAfter is how old an answer must be before an explicit "Read again" reads it anew; younger answers are kept, so
// that pressing it twice does not run every command twice. The pace of the connection still holds.
const AgainAfter = 5 * time.Second

// WithAgain marks a read that a person asked for explicitly ("Read again"): the readers read anew what is older than
// AgainAfter, instead of what their caches keep for a minute.
func WithAgain(ctx context.Context) context.Context { return context.WithValue(ctx, againKey{}, true) }

// TTL is how long a kept answer serves a read of ctx: ttl, or AgainAfter for an explicit "Read again".
func TTL(ctx context.Context, ttl time.Duration) time.Duration {
	if again, _ := ctx.Value(againKey{}).(bool); again {
		return min(ttl, AgainAfter)
	}
	return ttl
}
