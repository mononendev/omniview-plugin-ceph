package rbdread

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// Query asks for a page of images.
type Query struct {
	// Pool limits the page to one pool; "" is every pool with the application rbd.
	Pool string
	// Namespace limits the page to one namespace of the pool ("" inside the pointer is the default namespace); nil is the
	// default namespace and every named one.
	Namespace *string
	// Search keeps the images whose id (pool[/namespace]/image) holds the text, in any case.
	Search string
	// Cursor is the id after which the page starts: NextCursor of the page before.
	Cursor string
	// Limit is the images of the page: DefaultPage when 0, at most MaxPage.
	Limit int
}

// ID is the id of the record of an image: pool/image, or pool/namespace/image.
func ID(pool, namespace, name string) storage.ImageID {
	if namespace == "" {
		return storage.ImageID(pool + "/" + name)
	}
	return storage.ImageID(pool + "/" + namespace + "/" + name)
}

// imageRef is one name of a list.
type imageRef struct {
	pool, ns, name string
	id             string
}

// poolState collects what is read of one pool.
type poolState struct {
	pool       string
	namespaces []string // the named ones that were listed
	problems   []problem
	read       int
	unread     int
	images     int
	// mirrored namespaces: those with an image that the header shows as mirrored.
	lists []list
}

type list struct {
	ns string
	at time.Time
}

// Page is a page of images. Pending is how many images of the page have no header yet because the round of commands
// was used up: asking again reads more.
type Page struct {
	storage.ImageList
	Pending int `json:"pending"`
}

// Pools reads a page of the images of the pools with the application rbd. It runs at most roundCommands commands, one
// at a time and at the pace of the connection, and says in the part what it did not read: the next call goes on from what the
// cache holds. The names of every pool and namespace that the query names come first; headers are read only for the
// images of the page, and the trash and the mirroring only when one pool is asked for.
func (rd *Reader) Pools(ctx context.Context, pools []cluster.Pool, q Query) Page {
	out := Page{ImageList: storage.ImageList{Pools: []storage.PoolImages{}, Images: []storage.Image{}}}
	// The answer is as old as the oldest list of names it holds: a list that the cache kept is not read now.
	var oldest time.Time
	finish := func(p storage.Part) Page {
		at := rd.now()
		if !oldest.IsZero() && oldest.Before(at) {
			at = oldest
		}
		p.ReadAt = at.UTC().Format(time.RFC3339)
		out.Part = p
		return out
	}

	var rbd []cluster.Pool
	for _, p := range pools {
		if slices.Contains(p.Applications, "rbd") && (q.Pool == "" || p.Name == q.Pool) {
			rbd = append(rbd, p)
		}
	}
	sort.Slice(rbd, func(i, j int) bool { return rbd[i].Name < rbd[j].Name })
	if len(rbd) == 0 {
		why := "No pool of this cluster has the application rbd, so there are no block images."
		if q.Pool != "" {
			why = "This cluster has no pool named " + strconv.Quote(q.Pool) + " with the application rbd."
		}
		return finish(storage.Part{State: storage.StateNone, Reason: why})
	}

	rn := rd.newRound(roundCommands, cephcmd.PaceList)
	var all []problem
	reads, unreadLists, unreadPools, unreadNS := 0, 0, 0, 0
	var refs []imageRef
	states := make([]*poolState, 0, len(rbd))
	gone := rd.goneNotes()
	staleLists := time.Duration(0)

	for _, p := range rbd {
		ps := &poolState{pool: p.Name}
		states = append(states, ps)
		if _, err := cephcmd.NewPoolRef(p.Name, ""); err != nil {
			unreadPools++
			continue
		}
		spaces := []string{""}
		switch {
		case q.Namespace != nil:
			spaces = []string{*q.Namespace}
		default:
			nsl, err := cephcmd.RBDNamespaceLs(p.Name)
			if err != nil {
				break
			}
			names, st, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDNamespaceLs, pool: p.Name}, nsl)
			switch {
			case err == nil:
				reads++
				ps.read++
				staleLists = max(staleLists, ageOf(st))
				sort.Slice(names, func(i, j int) bool { return names[i].Name < names[j].Name })
				for _, n := range names {
					spaces = append(spaces, n.Name)
					ps.namespaces = append(ps.namespaces, n.Name)
				}
			case isOver(rn, err):
				ps.unread++
				unreadLists++
			default:
				// The default namespace is still listed: only the named ones are unknown.
				ps.problems = append(ps.problems, problemOf("pool "+p.Name+", namespaces", err))
			}
		}
		for _, ns := range spaces {
			ref, err := cephcmd.NewPoolRef(p.Name, ns)
			if err != nil {
				unreadNS++
				continue
			}
			cmd, err := cephcmd.RBDLs(ref)
			if err != nil {
				unreadNS++
				continue
			}
			key := ckey{cmd: cephcmd.CmdRBDLs, pool: p.Name, ns: ns}
			names, st, err := read(ctx, rd, rn, key, cmd)
			switch {
			case err == nil:
				reads++
				ps.read++
				staleLists = max(staleLists, ageOf(st))
				at := rd.readAt(key)
				ps.lists = append(ps.lists, list{ns: ns, at: at})
				if oldest.IsZero() || (!at.IsZero() && at.Before(oldest)) {
					oldest = at
				}
				for _, n := range names {
					id := string(ID(p.Name, ns, n))
					if t, ok := gone[id]; ok && t.After(at) {
						continue
					}
					refs = append(refs, imageRef{pool: p.Name, ns: ns, name: n, id: id})
					ps.images++
				}
			case isOver(rn, err):
				ps.unread++
				unreadLists++
			default:
				pr := problemOf(scopeOf(p.Name, ns), err)
				// A pool whose namespaces were refused refuses its names too: one refusal is said once.
				if !slices.ContainsFunc(ps.problems, func(q problem) bool { return q.kind == pr.kind && pr.kind == cephcmd.KindDenied }) {
					ps.problems = append(ps.problems, pr)
				}
			}
		}
		all = append(all, ps.problems...)
	}

	// The page.
	sort.Slice(refs, func(i, j int) bool { return refs[i].id < refs[j].id })
	matching := refs
	if q.Search != "" {
		needle := strings.ToLower(q.Search)
		matching = make([]imageRef, 0, len(refs))
		for _, r := range refs {
			if strings.Contains(strings.ToLower(r.id), needle) {
				matching = append(matching, r)
			}
		}
	}
	start := 0
	if q.Cursor != "" {
		start = sort.Search(len(matching), func(i int) bool { return matching[i].id > q.Cursor })
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultPage
	}
	limit = min(limit, MaxPage)
	end := min(start+limit, len(matching))
	page := matching[start:end]
	next := ""
	if end < len(matching) && end > start {
		next = page[len(page)-1].id
	}

	hr := rd.readHeaders(ctx, rn, page)
	all = append(all, hr.problems...)
	reads += hr.read

	// Per-pool totals, from what is known of every image of the pool and not only of this page.
	vanished := hr.vanished
	perPool := map[string]int{}
	for _, id := range hr.gone {
		perPool[poolOfID(id)]++
	}
	totalGone := len(hr.gone)
	for _, ps := range states {
		pi := storage.PoolImages{Pool: ps.pool, Namespaces: len(ps.namespaces), Images: max(ps.images-perPool[ps.pool], 0), Trash: 0,
			TrashList: []storage.TrashEntry{}}
		for _, r := range refs {
			if r.pool != ps.pool {
				continue
			}
			if info, ok, _ := held[*cephcmd.RBDInfo](ctx, rd, ckey{cmd: cephcmd.CmdRBDInfo, pool: r.pool, ns: r.ns, image: r.name}); ok {
				pi.HeadersRead++
				pi.Provisioned += info.Size
			}
		}
		pi.Part = partOf(ps.read, ps.problems, "")
		if ps.unread > 0 && ps.read == 0 && len(ps.problems) == 0 {
			pi.Part = storage.Part{State: storage.StatePartial, Reason: "Not read yet in this round."}
		}
		if q.Pool != "" {
			tr := rd.readTrash(ctx, rn, ps)
			pi.Mirroring = rd.readMirroring(ctx, rn, ps, &tr)
			pi.MirroringRead = tr.mirrored
			if tr.whole {
				pi.Trash, pi.TrashList, pi.TrashRead = len(tr.entries), tr.entries, true
			}
			all = append(all, tr.problems...)
			reads += tr.read
			if len(tr.problems) > 0 && pi.Part.State == storage.StateOK {
				pi.Part = partOf(ps.read, append(slices.Clone(ps.problems), tr.problems...), "")
			}
		}
		out.Pools = append(out.Pools, pi)
	}

	// The images of the page, with their headers.
	for _, r := range page {
		if slices.Contains(hr.gone, r.id) {
			continue
		}
		out.Images = append(out.Images, hr.images[r.id])
	}
	out.Total = max(len(matching)-totalGone, 0)
	out.NextCursor = next
	out.Pending = hr.unread

	var extra []string
	if hr.unreadable > 0 {
		extra = append(extra, count(hr.unreadable, "image name is", "image names are")+" not readable by the plugin: listed by name only, never put in a command.")
	}
	if unreadPools > 0 {
		extra = append(extra, count(unreadPools, "pool name is", "pool names are")+" not readable by the plugin: its images are not listed.")
	}
	if unreadNS > 0 {
		extra = append(extra, count(unreadNS, "namespace name is", "namespace names are")+" not readable by the plugin: its images are not listed.")
	}
	if vanished > 0 {
		extra = append(extra, count(vanished, "image was", "images were")+" deleted while they were read and "+plural(vanished, "is", "are")+" left out.")
	}
	if unreadLists > 0 {
		extra = append(extra, "The names of "+count(unreadLists, "list", "lists")+" (pool or namespace) were not read in this round: the plugin runs at most "+strconv.Itoa(cephcmd.PaceRate)+" rbd and radosgw-admin commands a minute, one at a time. They are read in the next rounds.")
	}
	if hr.unread > 0 {
		why := "for the same reason"
		if unreadLists == 0 {
			why = "the plugin runs at most " + strconv.Itoa(cephcmd.PaceRate) + " rbd and radosgw-admin commands a minute, one at a time"
		}
		extra = append(extra, "The headers of "+count(hr.unread, "image", "images")+" of this page are not read yet: "+why+". They are read in the next rounds.")
	}
	if age := max(staleLists, hr.stale); age > 0 {
		extra = append(extra, "Some answers are up to "+age.Round(time.Second).String()+" old: the round had no command left to read them again.")
	}
	part := partOf(reads, all, strings.Join(extra, " "))
	if part.State == storage.StateOK && out.Total == 0 && q.Search == "" && q.Cursor == "" {
		part = storage.Part{State: storage.StateNone, Reason: "The rbd pools hold no image."}
	}
	return finish(part)
}

func scopeOf(pool, ns string) string {
	if ns == "" {
		return "pool " + pool
	}
	return "pool " + pool + ", namespace " + ns
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func ageOf(s *stale) time.Duration {
	if s == nil {
		return 0
	}
	return s.age
}

// isOver says that err is no failure of the cluster: the round was used up, or an earlier command of it already found
// that the cluster does not answer and was told.
func isOver(rn *round, err error) bool {
	if errors.Is(err, errRoundOver) {
		return true
	}
	if rn.stopped != nil && err == rn.stopped {
		if !rn.told {
			rn.told = true
			return false
		}
		return true
	}
	return false
}

// poolOfID returns the pool of an image id: the pool names have no slash, so the id starts with the pool.
func poolOfID(id string) string {
	pool, _, _ := strings.Cut(id, "/")
	return pool
}

type headers struct {
	images     map[string]storage.Image
	gone       []string
	problems   []problem
	read       int
	unread     int
	unreadable int
	vanished   int
	stale      time.Duration
}

// readHeaders reads `rbd info` for the images of a page: first those without any header, then those whose header is
// old, until the round is used up. A pool that refuses `rbd info` is left alone for the rest of the page.
func (rd *Reader) readHeaders(ctx context.Context, rn *round, page []imageRef) headers {
	h := headers{images: make(map[string]storage.Image, len(page))}
	type target struct {
		ref imageRef
		cmd cephcmd.Command[*cephcmd.RBDInfo]
	}
	var targets []target
	for _, r := range page {
		img := storage.Image{ID: storage.ImageID(r.id), Pool: r.pool, Namespace: r.ns, Name: r.name, Features: []string{}, Flags: []string{},
			Children: []storage.ImageLink{}, SnapshotList: []storage.Snapshot{}, Watchers: []storage.Watcher{},
			Used: storage.Measure{State: storage.NotMeasured, Why: usedNotAsked}}
		ref, err := cephcmd.NewPoolRef(r.pool, r.ns)
		var cmd cephcmd.Command[*cephcmd.RBDInfo]
		if err == nil {
			var iref cephcmd.ImageRef
			if iref, err = cephcmd.NewImageRef(ref, r.name); err == nil {
				cmd, err = cephcmd.RBDInfoOf(iref)
			}
		}
		if err != nil {
			h.unreadable++
			// Listed by its shown name, under an id of its own made from the raw name: never a key or a link.
			img.Name, img.ID = storage.Shown(r.name), UnreadableID(r.id)
			rd.mu.Lock()
			rd.unreadable[img.ID] = ckey{cmd: cephcmd.CmdRBDLs, pool: r.pool, ns: r.ns, image: r.name}
			rd.mu.Unlock()
			h.images[r.id] = img
			continue
		}
		img.Readable = true
		img.LooksLike, img.Guest = LooksLike(r.name)
		h.images[r.id] = img
		targets = append(targets, target{r, cmd})
	}

	denied := map[string]bool{}
	pass := func(wantMissing bool) {
		for _, t := range targets {
			key := ckey{cmd: cephcmd.CmdRBDInfo, pool: t.ref.pool, ns: t.ref.ns, image: t.ref.name}
			if slices.Contains(h.gone, t.ref.id) || denied[t.ref.pool] || ctx.Err() != nil {
				continue
			}
			_, have, fresh := held[*cephcmd.RBDInfo](ctx, rd, key)
			if fresh || (wantMissing && have) {
				continue
			}
			_, st, err := read(ctx, rd, rn, key, t.cmd)
			switch {
			case err == nil:
				h.read++
				h.stale = max(h.stale, ageOf(st))
			case isOver(rn, err):
			case cephcmd.KindOf(err) == cephcmd.KindNotFound:
				rd.forget(t.ref.id)
				h.gone = append(h.gone, t.ref.id)
				h.vanished++
			default:
				p := problemOf("header of "+t.ref.id, err)
				if p.kind == cephcmd.KindDenied {
					denied[t.ref.pool] = true
					p.scope = "headers of pool " + t.ref.pool
				}
				if !slices.ContainsFunc(h.problems, func(q problem) bool { return q.scope == p.scope }) {
					h.problems = append(h.problems, p)
				}
			}
		}
	}
	pass(true)
	pass(false)

	for _, t := range targets {
		if slices.Contains(h.gone, t.ref.id) {
			continue
		}
		key := ckey{cmd: cephcmd.CmdRBDInfo, pool: t.ref.pool, ns: t.ref.ns, image: t.ref.name}
		info, ok, _ := held[*cephcmd.RBDInfo](ctx, rd, key)
		if !ok {
			if !denied[t.ref.pool] {
				h.unread++
			}
			continue
		}
		h.images[t.ref.id] = fillHeader(h.images[t.ref.id], info)
	}
	return h
}

const usedNotAsked = "The used bytes are measured only for an opened image, and only when fast-diff is on: without it rbd reads every object of the image."

// fillHeader sets the fields that rbd info gives.
func fillHeader(img storage.Image, info *cephcmd.RBDInfo) storage.Image {
	img.HeaderRead = true
	img.ImageID = info.ID
	img.Size, img.ObjectSize, img.Format = info.Size, info.ObjectSize, info.Format
	img.Features, img.Flags = nonNil(info.Features), nonNil(info.Flags)
	img.DataPool = info.DataPool
	img.Created, img.Modified = info.Created, info.Modified
	img.Snapshots = info.SnapshotCount
	if p := info.Parent; p != nil {
		parent := linkOf(p.Pool, p.Namespace, p.Image, p.Snapshot, p.Trash)
		img.Parent = &parent
	}
	if m := info.Mirroring; m != nil {
		img.Mirroring = &storage.Mirroring{Mode: m.Mode, State: m.State, Primary: m.Primary}
	}
	return img
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return slices.Clone(s)
}

type trash struct {
	entries  []storage.TrashEntry
	problems []problem
	read     int
	// whole: the trash of every listed namespace was read; mirrored: a mirroring status was read.
	whole, mirrored bool
}

// readTrash reads the trash of the namespaces of one pool that were listed.
func (rd *Reader) readTrash(ctx context.Context, rn *round, ps *poolState) trash {
	t := trash{entries: []storage.TrashEntry{}, whole: len(ps.lists) > 0 && ps.unread == 0}
	for _, l := range ps.lists {
		ref, err := cephcmd.NewPoolRef(ps.pool, l.ns)
		if err != nil {
			continue
		}
		cmd, err := cephcmd.RBDTrashLs(ref)
		if err != nil {
			continue
		}
		list, _, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDTrashLs, pool: ps.pool, ns: l.ns}, cmd)
		switch {
		case err == nil:
			t.read++
			for _, e := range list {
				t.entries = append(t.entries, storage.TrashEntry{
					ID: e.ID, Pool: ps.pool, Namespace: l.ns, Name: storage.Shown(e.Name), Source: strings.ToLower(e.Source), DeletedAt: e.DeletedAt, ExpiresAt: e.Deferment(),
				})
			}
		case isOver(rn, err):
			t.whole = false
		default:
			t.whole = false
			t.problems = append(t.problems, problemOf("trash of "+scopeOf(ps.pool, l.ns), err))
		}
	}
	return t
}

// readMirroring reads the mirroring summary of each namespace of the pool that has an image whose header shows
// mirroring, and gives the worst health. It runs no command for a pool without such an image: `rbd mirror pool status`
// fails on a pool where mirroring is not enabled.
func (rd *Reader) readMirroring(ctx context.Context, rn *round, ps *poolState, t *trash) string {
	rank := map[string]int{"OK": 1, "WARNING": 2, "ERROR": 3}
	worst := ""
	for _, l := range ps.lists {
		if !rd.anyMirrored(ps.pool, l.ns) {
			continue
		}
		ref, err := cephcmd.NewPoolRef(ps.pool, l.ns)
		if err != nil {
			continue
		}
		cmd, err := cephcmd.RBDMirrorPoolStatus(ref)
		if err != nil {
			continue
		}
		m, _, err := read(ctx, rd, rn, ckey{cmd: cephcmd.CmdRBDMirrorPoolStatus, pool: ps.pool, ns: l.ns}, cmd)
		switch {
		case err == nil:
			t.read++
			t.mirrored = true
			h := strings.ToUpper(m.Summary.Health)
			if h == "" {
				h = "UNKNOWN"
			}
			if rank[h] > rank[worst] || worst == "" {
				worst = h
			}
		case isOver(rn, err):
		default:
			t.problems = append(t.problems, problemOf("mirroring of "+scopeOf(ps.pool, l.ns), err))
		}
	}
	return worst
}

// anyMirrored says whether a header that is held for the pool and namespace shows mirroring.
func (rd *Reader) anyMirrored(pool, ns string) bool {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	for k, e := range rd.cache {
		if k.cmd != cephcmd.CmdRBDInfo || k.pool != pool || k.ns != ns || e.done != nil || e.err != nil {
			continue
		}
		if info, ok := e.val.(*cephcmd.RBDInfo); ok && info.Mirroring != nil {
			return true
		}
	}
	return false
}

// UnreadableID is the id of an image whose name the plugin does not put in a command: a hash of its raw id, so that two
// such names never share a record, as the buckets do.
func UnreadableID(rawID string) storage.ImageID {
	h := fnv.New64a()
	h.Write([]byte(rawID))
	return storage.ImageID(fmt.Sprintf("unreadable:%016x", h.Sum64()))
}
