package rbdread

import (
	"context"
	"strconv"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// Opened is an image that a person opened, with the state of each part that was read for it: a part that failed does
// not take the others with it, and its reason is told.
type Opened struct {
	Image     storage.Image `json:"image"`
	Snapshots storage.Part  `json:"snapshots"`
	Children  storage.Part  `json:"children"`
	Watchers  storage.Part  `json:"watchers"`
	Used      storage.Part  `json:"used"`
}

// PaceUsedUp is the detail of the failure of an opened image that got no command from the pace of the connection.
const PaceUsedUp = "the tool command pace of the connection is used up"

// PaceBusy is the detail of the failure of an opened image whose round ended while another command held the lane.
const PaceBusy = "another tool command of the connection ran until the end of the round"

// notRead is the part of a command that the round had no turn for.
var notRead = storage.Part{State: storage.StatePartial, Reason: "Not read yet: the plugin runs at most " + strconv.Itoa(cephcmd.PaceRate) + " rbd and radosgw-admin commands a minute, one at a time. It is read in a next round."}

func failedPart(scope string, err error) storage.Part {
	p := problemOf(scope, err)
	return storage.Part{State: stateOf(p.kind), Reason: p.String() + "."}
}

// Image reads an image for its page: the header, and then the snapshots, the clones, the watchers and, only when the
// header shows a valid fast-diff, the used bytes. The addresses of the watchers are kept only when sensitive is true.
// An error is returned only when the header cannot be read: the image is then not shown. An image that is gone is a
// cephcmd.KindNotFound error, and the lists forget it.
func (rd *Reader) Image(ctx context.Context, ref cephcmd.ImageRef, sensitive bool) (Opened, error) {
	rn := rd.newRound(imageCommands, cephcmd.PaceOpened)
	id := string(ID(ref.Pool, ref.Namespace, ref.Image))
	infoCmd, err := cephcmd.RBDInfoOf(ref)
	if err != nil {
		return Opened{}, err
	}
	info, _, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDInfo, pool: ref.Pool, ns: ref.Namespace, image: ref.Image}, infoCmd)
	if err != nil {
		if cephcmd.KindOf(err) == cephcmd.KindNotFound {
			rd.forget(id)
		}
		if isOver(rn, err) && rn.stopped == nil {
			detail := PaceUsedUp
			if rn.busy {
				detail = PaceBusy
			}
			return Opened{}, &cephcmd.Error{Command: cephcmd.CmdRBDInfo, Kind: cephcmd.KindUnavailable, Detail: detail}
		}
		return Opened{}, err
	}
	img := storage.Image{ID: storage.ImageID(id), Pool: ref.Pool, Namespace: ref.Namespace, Name: ref.Image, Readable: true,
		Features: []string{}, Flags: []string{}, Children: []storage.ImageLink{}, SnapshotList: []storage.Snapshot{}, Watchers: []storage.Watcher{},
		Used: storage.Measure{State: storage.NotMeasured, Why: usedNotAsked}}
	img.LooksLike, img.Guest = LooksLike(ref.Image)
	img = fillHeader(img, info)
	out := Opened{Image: img}
	scope := func(what string) string { return what + " of " + id }
	part := func(err error, what string) storage.Part {
		if isOver(rn, err) && rn.stopped == nil {
			return notRead
		}
		return failedPart(scope(what), err)
	}

	if cmd, err := cephcmd.RBDSnapLs(ref); err == nil {
		snaps, _, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDSnapLs, pool: ref.Pool, ns: ref.Namespace, image: ref.Image}, cmd)
		if err != nil {
			out.Snapshots = part(err, "snapshots")
		} else {
			out.Snapshots = storage.Part{State: storage.StateOK}
			var newest uint64
			for _, s := range snaps {
				kind := s.Namespace.Type
				switch kind {
				case "user", "trash", "group", "mirror":
				default:
					kind = "unknown"
				}
				out.Image.SnapshotList = append(out.Image.SnapshotList, storage.Snapshot{
					ID: s.ID, Name: s.Name, Size: s.Size, Kind: kind, Protected: s.Protected == "true", Created: s.Timestamp,
					Used: storage.Measure{State: storage.NotMeasured, Why: usedNotAsked},
				})
				if kind == "user" && (newest == 0 || s.ID > newest) {
					newest, out.Image.NewestSnapshot = s.ID, s.Timestamp
				}
			}
		}
	}

	if cmd, err := cephcmd.RBDChildren(ref); err == nil {
		kids, _, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDChildren, pool: ref.Pool, ns: ref.Namespace, image: ref.Image}, cmd)
		switch {
		case err != nil && cephcmd.KindOf(err) == cephcmd.KindDenied:
			// Measured on 20.2: rbd looks for clones in every pool of the cluster, so a user with the rbd profile on
			// some pools only is refused for every image that has a snapshot.
			out.Children = storage.Part{State: storage.StateDenied, Reason: "cephx refused the clones: rbd looks for them in every pool of the cluster, and the rbd user has the read-only rbd profile on some pools only. `profile rbd-read-only` without a pool shows them."}
		case err != nil:
			out.Children = part(err, "clones")
		default:
			out.Children = storage.Part{State: storage.StateOK}
			out.Image.ChildrenRead = true
			unnamed := 0
			for _, k := range kids {
				if k.Pool == "" || k.Image == "" {
					unnamed++
					continue
				}
				out.Image.Children = append(out.Image.Children, linkOf(k.Pool, k.Namespace, k.Image, "", k.Trash))
			}
			if unnamed > 0 {
				out.Children = storage.Part{State: storage.StatePartial, Reason: count(unnamed, "clone is", "clones are") + " in a pool that no longer exists or has no name, and " + plural(unnamed, "is", "are") + " left out."}
			}
		}
	}

	if cmd, err := cephcmd.RBDStatusOf(ref); err == nil {
		st, _, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDStatus, pool: ref.Pool, ns: ref.Namespace, image: ref.Image}, cmd)
		if err != nil {
			out.Watchers = part(err, "watchers")
		} else {
			out.Watchers = storage.Part{State: storage.StateOK}
			out.Image.WatchersRead = true
			for _, w := range st.Watchers {
				watcher := storage.Watcher{Client: "client." + strconv.FormatUint(w.Client, 10)}
				if sensitive {
					watcher.Address = w.Address
				}
				out.Image.Watchers = append(out.Image.Watchers, watcher)
			}
		}
	}

	out.Used = rd.readUsed(ctx, rn, ref, info, &out)
	return out, nil
}

// readUsed measures the used bytes, and only with a valid fast-diff: without it `rbd du` reads every object of the image.
// The bytes of the image are the sum of the lines of du (what the snapshots hold and what changed since the newest);
// a snapshot's bytes are what only it holds. Only user snapshots are counted by du.
func (rd *Reader) readUsed(ctx context.Context, rn *round, ref cephcmd.ImageRef, info *cephcmd.RBDInfo, out *Opened) storage.Part {
	notMeasured := func(why string) storage.Part {
		out.Image.Used = storage.Measure{State: storage.NotMeasured, Why: why}
		for i := range out.Image.SnapshotList {
			out.Image.SnapshotList[i].Used = out.Image.Used
		}
		return storage.Part{State: storage.StateOK, Reason: why}
	}
	if !info.FastDiff() {
		return notMeasured(whyNoFastDiff(info))
	}
	cmd, err := cephcmd.RBDDuOf(ref, info)
	if err != nil {
		return notMeasured(err.Error())
	}
	du, _, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDDu, pool: ref.Pool, ns: ref.Namespace, image: ref.Image}, cmd)
	if err != nil {
		var p storage.Part
		if isOver(rn, err) && rn.stopped == nil {
			p = notRead
		} else {
			p = failedPart("used bytes of "+string(out.Image.ID), err)
		}
		out.Image.Used = storage.Measure{State: storage.NotMeasured, Why: p.Reason}
		return p
	}
	var total uint64
	for _, row := range du.Images {
		total += row.Used
		if row.Snapshot == "" {
			continue
		}
		for i := range out.Image.SnapshotList {
			if s := &out.Image.SnapshotList[i]; s.ID == row.SnapshotID {
				s.Used = storage.Measure{State: storage.Measured, Bytes: row.Used}
			}
		}
	}
	for i := range out.Image.SnapshotList {
		if s := &out.Image.SnapshotList[i]; s.Used.State != storage.Measured {
			s.Used = storage.Measure{State: storage.NotMeasured, Why: "rbd du counts only user snapshots."}
		}
	}
	out.Image.Used = storage.Measure{State: storage.Measured, Bytes: total}
	return storage.Part{State: storage.StateOK}
}

func whyNoFastDiff(info *cephcmd.RBDInfo) string {
	has := func(l []string, w string) bool {
		for _, x := range l {
			if x == w {
				return true
			}
		}
		return false
	}
	if has(info.Flags, "object map invalid") || has(info.Flags, "fast diff invalid") {
		return "The object map or the fast-diff map of this image is flagged invalid: measuring would read every object. Rebuilding the map is a change this plugin does not make."
	}
	return "fast-diff is off for this image: measuring would read every object."
}

// linkOf is the link to a parent or a clone. A link whose names fail the checks of the plugin is shown, under an id of
// its own, and is not opened by a page.
func linkOf(pool, ns, image, snapshot string, trash bool) storage.ImageLink {
	l := storage.ImageLink{ID: ID(pool, ns, image), Pool: pool, Namespace: ns, Name: image, Snapshot: snapshot, Trash: trash}
	if pref, err := cephcmd.NewPoolRef(pool, ns); err == nil {
		_, err = cephcmd.NewImageRef(pref, image)
		l.Readable = err == nil
	}
	if !l.Readable {
		l.ID, l.Pool, l.Namespace, l.Name, l.Snapshot = UnreadableID(string(l.ID)), storage.Shown(pool), storage.Shown(ns), storage.Shown(image), storage.Shown(snapshot)
	}
	return l
}
