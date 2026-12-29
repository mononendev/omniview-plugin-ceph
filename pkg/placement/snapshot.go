package placement

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
)

// Options configure a Snapshot. The zero value is valid.
type Options struct {
	// Workers is the number of goroutines used to map one pool. 0 means
	// runtime.GOMAXPROCS(0). Results do not depend on it.
	Workers int
	// MaxPGsPerPool refuses pools with a larger pg_num (bounded memory).
	// 0 means 1<<20.
	MaxPGsPerPool uint32
	// MaxShardsPerPool refuses pools whose pg_num × size is larger.
	// 0 means 1<<22 (4,194,304).
	MaxShardsPerPool int
	// MaxShardsPerSnapshot refuses snapshots whose sum of pg_num × size over
	// all pools is larger. A cached pool costs about 16 bytes per shard.
	// 0 means 1<<24 (16,777,216).
	MaxShardsPerSnapshot int
	// MaxDrawsPerPG bounds the CRUSH work for one PG (one draw is one bucket
	// item evaluated by straw2). A PG that needs more is refused with
	// ReasonLimit, which refuses its pool. 0 means 1<<20 (about 0.1 s);
	// the 1,000-OSD acceptance map needs at most 436 per PG.
	MaxDrawsPerPG int64
	// MaxDrawsPerCall bounds the CRUSH work of one MapPool or one Derive
	// (its upmap cleanup) over all PGs. 0 means 1<<29 (about a minute on
	// one core); the 1,000-OSD acceptance map needs 2.8·10^6 for its largest
	// pool (32,768 PGs).
	MaxDrawsPerCall int64
}

func (o Options) workers() int {
	if o.Workers > 0 {
		return o.Workers
	}
	return runtime.GOMAXPROCS(0)
}

func (o Options) maxPGs() uint32 {
	if o.MaxPGsPerPool > 0 {
		return o.MaxPGsPerPool
	}
	return defaultMaxPGs
}

func (o Options) maxDrawsPG() int64 {
	if o.MaxDrawsPerPG > 0 {
		return o.MaxDrawsPerPG
	}
	return defaultMaxDrawsPerPG
}

func (o Options) callBudget() *drawBudget {
	b := &drawBudget{limit: defaultMaxDrawsPerCall}
	if o.MaxDrawsPerCall > 0 {
		b.limit = o.MaxDrawsPerCall
	}
	return b
}

func (o Options) maxShardsPool() int {
	if o.MaxShardsPerPool > 0 {
		return o.MaxShardsPerPool
	}
	return 1 << 22
}

func (o Options) maxShardsSnapshot() int {
	if o.MaxShardsPerSnapshot > 0 {
		return o.MaxShardsPerSnapshot
	}
	return 1 << 24
}

// Key identifies a snapshot: the cluster, the OSD map epoch it was decoded
// from, and a canonical description of the changes applied by Derive
// (empty for a snapshot decoded from the cluster).
type Key struct {
	FSID    string
	Epoch   uint32
	Changes string
}

// Snapshot is an immutable view of the placement state of one cluster at one
// epoch (possibly with simulated changes). All methods are safe for
// concurrent use. Results are computed on demand and cached per pool.
type Snapshot struct {
	key   Key
	crush *CrushMap
	osd   *OSDMap // tables (upmap, temp), EC profiles; pools and OSD state below may differ

	pools     []*pool
	poolIndex map[int64]int
	exists    []bool
	up        []bool
	rw        []uint32
	affinity  []uint32
	oldWeight []uint32
	rwUnknown []bool // nil, or true for non-existent OSDs whose reweight is unknown

	// upmap tables; shared with osd until Derive cleans them
	upmap          map[PGID][]int32
	upmapItems     map[PGID][][2]int32
	upmapPrimaries map[PGID]int32

	// cleanupDepends lists, per PG, assumed reweights that decided an upmap
	// cleanup of a derived snapshot in a way that changes the PG's result.
	cleanupDepends map[PGID][]AssumedRead

	approx     []string         // reasons every pool is not exact (derived edits)
	approxPool map[int64]string // per-pool reasons (upmap cleanup)
	unverified bool             // no osd tree: the CRUSH dump was not cross-checked
	opts       Options
	ln         *lnTables
	slots      []*poolSlot // parallel to pools
}

type poolSlot struct {
	lock chan struct{}
	res  atomic.Pointer[poolResult]
}

func newSlot() *poolSlot { return &poolSlot{lock: make(chan struct{}, 1)} }

// get returns the cached result or computes it. Only one goroutine computes;
// others wait unless their context ends. Context errors are not cached.
func (sl *poolSlot) get(ctx context.Context, compute func() (*poolResult, error)) (*poolResult, error) {
	if r := sl.res.Load(); r != nil {
		return r, nil
	}
	select {
	case sl.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-sl.lock }()
	if r := sl.res.Load(); r != nil {
		return r, nil
	}
	r, err := compute()
	if err != nil {
		return nil, err
	}
	sl.res.Store(r)
	return r, nil
}

// Load decodes the three documents and builds a snapshot. osdTree may be
// nil; then the reweight of OSDs that are in CRUSH but no longer exist is
// unknown, assumed 0, every PG whose result depends on it is marked
// AssumedReweight, and the snapshot is Unverified.
func Load(crushDump, osdDump, osdTree []byte, opts Options) (*Snapshot, error) {
	cm, err := ParseCrushMap(crushDump)
	if err != nil {
		return nil, err
	}
	om, err := ParseOSDMap(osdDump)
	if err != nil {
		return nil, err
	}
	var tree *OSDTree
	if osdTree != nil {
		if tree, err = ParseOSDTree(osdTree); err != nil {
			return nil, err
		}
	}
	return New(cm, om, tree, opts)
}

// New builds a snapshot from decoded documents. tree may be nil (see Load).
// The tree must describe the same epoch as osdMap: every OSD that exists in
// the OSD map must appear with the same state, otherwise New fails.
func New(crush *CrushMap, osdMap *OSDMap, tree *OSDTree, opts Options) (*Snapshot, error) {
	if crush == nil || osdMap == nil {
		return nil, errors.New("placement: crush map and osd map are required")
	}
	ln, err := lnTablesOnce()
	if err != nil {
		return nil, err
	}
	s := &Snapshot{
		key:      Key{FSID: osdMap.fsid, Epoch: osdMap.epoch},
		crush:    crush,
		osd:      osdMap,
		pools:    osdMap.pools,
		exists:   osdMap.exists,
		up:       osdMap.up,
		rw:       osdMap.reweight,
		affinity: osdMap.affinity,
		opts:     opts,
		ln:       ln,

		oldWeight:      osdMap.oldWeight,
		upmap:          osdMap.upmap,
		upmapItems:     osdMap.upmapItems,
		upmapPrimaries: osdMap.upmapPrimaries,
	}
	if err := s.applyTree(tree); err != nil {
		return nil, err
	}
	if tree == nil {
		s.unverified = true
	} else if err := crossCheck(crush, osdMap, tree); err != nil {
		return nil, err
	}
	if err := s.checkShards(); err != nil {
		return nil, err
	}
	s.indexPools()
	s.slots = make([]*poolSlot, len(s.pools))
	for i := range s.slots {
		s.slots[i] = newSlot()
	}
	return s, nil
}

func (s *Snapshot) indexPools() {
	s.poolIndex = make(map[int64]int, len(s.pools))
	for i, p := range s.pools {
		s.poolIndex[p.id] = i
	}
}

// applyTree fills the reweight of non-existent OSDs and cross-checks the
// others.
func (s *Snapshot) applyTree(tree *OSDTree) error {
	var rw []uint32
	var unknown []bool
	for o := range s.exists {
		if s.exists[o] {
			if tree != nil {
				if d, ok := tree.devices[int32(o)]; ok {
					if !d.exists || d.up != s.up[o] || d.reweight != s.rw[o] || d.affinity != s.affinity[o] {
						return &DecodeError{Doc: docTree, Msg: fmt.Sprintf("osd.%d differs from the osd dump (different epoch?)", o)}
					}
				}
			}
			continue
		}
		if rw == nil {
			rw = append([]uint32(nil), s.rw...)
		}
		if tree != nil {
			if d, ok := tree.devices[int32(o)]; ok {
				if d.exists {
					return &DecodeError{Doc: docTree, Msg: fmt.Sprintf("osd.%d exists in the tree but not in the osd dump (different epoch?)", o)}
				}
				rw[o] = d.reweight
				continue
			}
		}
		// No value: assume 0 and flag PGs whose result depends on it (CRUSH
		// is_out, upmap targets, upmap primaries).
		rw[o] = 0
		if unknown == nil {
			unknown = make([]bool, len(s.exists))
		}
		unknown[o] = true
	}
	if tree != nil {
		for id, d := range tree.devices {
			if d.exists && (int(id) >= len(s.exists) || !s.exists[id]) {
				return &DecodeError{Doc: docTree, Msg: fmt.Sprintf("osd.%d exists in the tree but not in the osd dump (different epoch?)", id)}
			}
		}
	}
	if rw != nil {
		s.rw = rw
	}
	s.rwUnknown = unknown
	return nil
}

// checkShards enforces MaxShardsPerSnapshot over all pools.
func (s *Snapshot) checkShards() error {
	total := 0
	for _, p := range s.pools {
		total += int(p.pgNum) * p.size
		if total > s.opts.maxShardsSnapshot() {
			return unsupported(ReasonLimit, "pg_num × size over all pools exceeds the limit %d", s.opts.maxShardsSnapshot())
		}
	}
	return nil
}

// Unverified reports that no osd tree was given, so the CRUSH dump was not
// cross-checked against the OSD map and the reweight of OSDs that no longer
// exist is assumed 0.
func (s *Snapshot) Unverified() bool { return s.unverified }

// Key returns the identity of the snapshot.
func (s *Snapshot) Key() Key { return s.key }

// CrushMap returns the CRUSH map of the snapshot (immutable).
func (s *Snapshot) CrushMap() *CrushMap { return s.crush }

// Approximations lists why results of this snapshot may differ from Ceph
// (derived edits whose effect in Ceph is not verified). Empty: exact.
func (s *Snapshot) Approximations() []string {
	out := append([]string(nil), s.approx...)
	ids := make([]int64, 0, len(s.approxPool))
	for id := range s.approxPool {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		out = append(out, fmt.Sprintf("pool %d: %s", id, s.approxPool[id]))
	}
	return out
}

// poolApprox reports whether results of pool id may differ from Ceph.
func (s *Snapshot) poolApprox(id int64) bool {
	_, ok := s.approxPool[id]
	return len(s.approx) > 0 || ok
}

// PoolInfo describes a pool.
type PoolInfo struct {
	ID        int64
	Name      string
	Erasure   bool
	Size      int
	MinSize   int
	CrushRule int64
	PGNum     uint32
	PGPNum    uint32
	Flags     uint64
	// Err is the refusal that applies to the whole pool, nil if it can be
	// mapped.
	Err error
}

// Pools lists the pools in id order.
func (s *Snapshot) Pools() []PoolInfo {
	out := make([]PoolInfo, len(s.pools))
	for i, p := range s.pools {
		out[i] = s.poolInfo(p)
	}
	return out
}

// Pool returns one pool.
func (s *Snapshot) Pool(id int64) (PoolInfo, error) {
	p, err := s.pool(id)
	if err != nil {
		return PoolInfo{}, err
	}
	return s.poolInfo(p), nil
}

func (s *Snapshot) poolInfo(p *pool) PoolInfo {
	_, err := s.poolRule(p)
	return PoolInfo{
		ID: p.id, Name: p.name, Erasure: p.erasure(), Size: p.size, MinSize: p.minSize,
		CrushRule: p.crushRule, PGNum: p.pgNum, PGPNum: p.pgpNum, Flags: p.flags, Err: err,
	}
}

func (s *Snapshot) pool(id int64) (*pool, error) {
	i, ok := s.poolIndex[id]
	if !ok {
		return nil, fmt.Errorf("%w: pool %d", ErrNotFound, id)
	}
	return s.pools[i], nil
}

// poolRule returns the rule of a pool (nil if crush_rule < 0) or the refusal.
func (s *Snapshot) poolRule(p *pool) (*rule, error) {
	if p.err != nil {
		return nil, p.err
	}
	if p.pgNum > s.opts.maxPGs() {
		e := unsupported(ReasonLimit, "pool %q has pg_num %d, limit %d", p.name, p.pgNum, s.opts.maxPGs())
		e.Pool = p.id
		return nil, e
	}
	if int(p.pgNum)*p.size > s.opts.maxShardsPool() {
		e := unsupported(ReasonLimit, "pool %q has pg_num × size %d, limit %d", p.name, int(p.pgNum)*p.size, s.opts.maxShardsPool())
		e.Pool = p.id
		return nil, e
	}
	if p.crushRule < 0 {
		return nil, nil
	}
	r, ok := s.crush.rules[p.crushRule]
	if !ok {
		e := unsupported(ReasonInvalidMap, "pool %q uses rule %d, which does not exist", p.name, p.crushRule)
		e.Pool = p.id
		e.Rule = p.crushRule
		return nil, e
	}
	if r.err != nil {
		return nil, withPool(r.err, p.id)
	}
	return r, nil
}

// OSDInfo describes the OSD-map state of one OSD.
type OSDInfo struct {
	ID              int32
	Exists          bool
	Up              bool
	Reweight        uint32 // 16.16; 0 = out
	PrimaryAffinity uint32 // 16.16
	// ReweightUnknown: the OSD does not exist and its reweight is not in the
	// osd tree (a purged OSD, or no tree was given); it is assumed 0 and every
	// result that depends on it says so (Mapping.Assumed).
	ReweightUnknown bool
}

// OSD returns the state of an OSD id in 0..max_osd-1.
func (s *Snapshot) OSD(id int32) (OSDInfo, error) {
	if id < 0 || int(id) >= len(s.exists) {
		return OSDInfo{}, fmt.Errorf("%w: osd.%d", ErrNotFound, id)
	}
	return OSDInfo{
		ID: id, Exists: s.exists[id], Up: s.up[id], Reweight: s.rw[id], PrimaryAffinity: s.affinity[id],
		ReweightUnknown: s.rwUnknown != nil && s.rwUnknown[id],
	}, nil
}

// MaxOSD returns max_osd.
func (s *Snapshot) MaxOSD() int32 { return int32(len(s.exists)) }

// ---- per-PG pipeline (SPEC.md 3, 14) ---------------------------------------

func pgMask(n uint32) uint32 {
	// 2^(bit length of n-1) - 1
	v := n - 1
	v |= v >> 1
	v |= v >> 2
	v |= v >> 4
	v |= v >> 8
	v |= v >> 16
	return v
}

func stableMod(x, n, mask uint32) uint32 {
	if x&mask < n {
		return x & mask
	}
	return x & (mask >> 1)
}

func placementSeed(p *pool, ps uint32) uint32 {
	s := stableMod(ps, p.pgpNum, pgMask(p.pgpNum))
	if p.flags&flagHashPSPool != 0 {
		return hash2(s, uint32(p.id))
	}
	return s + uint32(p.id)
}

type pgOut struct {
	raw, up, acting    []int32
	rawP, upP, actingP int32
	// assumed lists the assumed reweights the result depends on.
	assumed       []AssumedRead
	actingRefused bool
}

func (s *Snapshot) newWork(p *pool) *work {
	w := newWork(s.crush, &s.ln.all)
	w.maxPGDraws = s.opts.maxDrawsPG()
	w.rw = s.rw
	w.rwUnknown = s.rwUnknown
	if set := s.crush.chooseArgsFor(p.id); set != nil {
		w.args = set.byBucket
	}
	return w
}

func (s *Snapshot) existsOSD(o int32) bool { return o >= 0 && int(o) < len(s.exists) && s.exists[o] }

// rwOf returns the reweight of a valid OSD id and notes when it is assumed.
// In the alternative run (w.alt) an assumed reweight reads as 1.0.
func (s *Snapshot) rwOf(w *work, o int32, path AssumedPath) uint32 {
	if s.rwUnknown != nil && s.rwUnknown[o] {
		w.noteAssumed(o, path)
		if w.alt {
			return 0x10000
		}
	}
	return s.rw[o]
}

// targetOut: 0 <= t < max_osd and reweight 0.
func (s *Snapshot) targetOut(w *work, t int32) bool {
	return t >= 0 && int(t) < len(s.rw) && s.rwOf(w, t, PathUpmap) == 0
}

func firstReal(l []int32) int32 {
	for _, o := range l {
		if o != NoOSD {
			return o
		}
	}
	return -1
}

// keep filters l in place: entries failing ok are removed (replicated) or
// replaced with NoOSD (erasure).
func keep(l []int32, erasure bool, ok func(int32) bool) []int32 {
	if erasure {
		for i, o := range l {
			if o != NoOSD && !ok(o) {
				l[i] = NoOSD
			}
		}
		return l
	}
	out := l[:0]
	for _, o := range l {
		if o != NoOSD && ok(o) {
			out = append(out, o)
		}
	}
	return out
}

// mapPG computes one PG with the snapshot's upmap entries and records the
// assumed reweights the result depends on: a PG whose result is the same
// with every assumed reweight read as 1.0 does not depend on them (upmap
// paths are zero/non-zero tests, so 0 and 1.0 cover every value); a CRUSH
// is_out read always counts, because partial values could matter.
func (s *Snapshot) mapPG(ctx context.Context, w *work, p *pool, r *rule, ps uint32, o *pgOut) error {
	pg := PGID{Pool: p.id, PS: ps}
	e := s.entries(pg)
	w.pgReads = w.pgReads[:0]
	w.pgDraws = 0
	if err := s.mapPGWith(ctx, w, p, r, ps, e, o); err != nil {
		return s.drawRefusal(err, p, pg)
	}
	o.assumed = o.assumed[:0]
	if len(w.pgReads) > 0 {
		reads := append(o.assumed, w.pgReads...)
		dep := slices.ContainsFunc(reads, func(a AssumedRead) bool { return a.Path == PathCRUSH })
		if !dep {
			w.alt = true
			err := s.mapPGWith(ctx, w, p, r, ps, e, &w.altOut)
			w.alt = false
			if err != nil {
				return s.drawRefusal(err, p, pg)
			}
			dep = !sameOut(o, &w.altOut)
		}
		if dep {
			o.assumed = reads
		}
	}
	for _, a := range s.cleanupDepends[pg] {
		if !slices.Contains(o.assumed, a) {
			o.assumed = append(o.assumed, a)
		}
	}
	return nil
}

// drawRefusal turns errPGDraws into the refusal of the pool, naming the PG.
func (s *Snapshot) drawRefusal(err error, p *pool, pg PGID) error {
	if !errors.Is(err, errPGDraws) {
		return err
	}
	e := unsupported(ReasonLimit, "pool %q: PG %s needs more than %d CRUSH draws (Options.MaxDrawsPerPG); the rule has too many tries for the failure domains left",
		p.name, pg, s.opts.maxDrawsPG())
	e.Pool = p.id
	e.Rule = p.crushRule
	e.PG = pg.String()
	return e
}

func callRefusal(p *pool, limit int64, what string) error {
	e := unsupported(ReasonLimit, "%s needs more than %d CRUSH draws (Options.MaxDrawsPerCall)", what, limit)
	if p != nil {
		e.Pool = p.id
	}
	return e
}

func sameOut(a, b *pgOut) bool {
	return slices.Equal(a.raw, b.raw) && slices.Equal(a.up, b.up) && slices.Equal(a.acting, b.acting) &&
		a.rawP == b.rawP && a.upP == b.upP && a.actingP == b.actingP
}

// mapPGWith computes one PG with the given upmap entries (SPEC.md 14).
func (s *Snapshot) mapPGWith(ctx context.Context, w *work, p *pool, r *rule, ps uint32, e pgEntries, o *pgOut) error {
	pg := PGID{Pool: p.id, PS: ps}
	x := placementSeed(p, ps)
	ec := p.erasure()
	exists := s.existsOSD
	live := func(v int32) bool { return s.existsOSD(v) && s.up[v] }

	// 14.1 raw
	raw := o.raw[:0]
	if r != nil {
		var err error
		if raw, err = w.doRule(ctx, r, x, p.size, raw); err != nil {
			return err
		}
	}
	raw = keep(raw, ec, exists)
	o.raw = raw
	o.rawP = firstReal(raw)

	// 14.2 upmap
	l := append(o.up[:0], raw...)
	l = s.applyUpmap(w, e, l)

	// 14.3 up
	l = keep(l, ec, live)
	upP := firstReal(l)

	// 14.4 primary affinity
	upP = s.applyAffinity(x, l, ec, upP)
	o.up = l
	o.upP = upP

	// 14.5 acting
	o.actingRefused = false
	a := o.acting[:0]
	tempUsed := false
	if t, ok := s.osd.pgTemp[pg]; ok {
		if p.flags&flagECOptimization != 0 {
			o.actingRefused = true
		}
		a = append(a, t...)
		a = keep(a, ec, live)
		tempUsed = len(a) > 0
	}
	if !tempUsed {
		a = append(a[:0], l...)
	}
	o.acting = a
	switch pt, ok := s.osd.primaryTemp[pg]; {
	case ok:
		o.actingP = pt
	case tempUsed:
		o.actingP = firstReal(a)
	default:
		o.actingP = upP
	}
	if o.actingRefused {
		o.acting = o.acting[:0]
		o.actingP = -1
	}
	return nil
}

func (s *Snapshot) applyUpmap(w *work, e pgEntries, l []int32) []int32 {
	if e.hasUpmap {
		for _, t := range e.upmap {
			if s.targetOut(w, t) {
				return l // whole entry ignored; items and primaries not applied
			}
		}
		l = append(l[:0], e.upmap...)
	}
	if e.hasItems {
		for _, pr := range e.items {
			from, to := pr[0], pr[1]
			if contains(l, to) {
				continue
			}
			if to != NoOSD && s.targetOut(w, to) {
				continue
			}
			for i, v := range l {
				if v == from {
					l[i] = to
					break
				}
			}
		}
	}
	if q := e.prim; e.hasPrim && q != NoOSD && q >= 0 && int(q) < len(s.rw) && s.rwOf(w, q, PathUpmap) != 0 {
		for i := 1; i < len(l); i++ {
			if l[i] == q {
				l[0], l[i] = l[i], l[0]
				break
			}
		}
	}
	return l
}

func (s *Snapshot) applyAffinity(x uint32, l []int32, ec bool, upP int32) int32 {
	any := false
	for _, o := range l {
		if o != NoOSD && s.affinity[o] != 0x10000 {
			any = true
			break
		}
	}
	if !any {
		return upP
	}
	pos, rejected := -1, -1
	for i, o := range l {
		if o == NoOSD {
			continue
		}
		a := s.affinity[o]
		if a == 0x10000 || (hash2(x, uint32(o))>>16) < a {
			pos = i
			break
		}
		if rejected < 0 {
			rejected = i
		}
	}
	if pos < 0 {
		pos = rejected
	}
	if pos < 0 {
		return upP
	}
	prim := l[pos]
	if !ec && pos > 0 {
		copy(l[1:pos+1], l[0:pos])
		l[0] = prim
	}
	return prim
}

// ---- pool results ----------------------------------------------------------

const (
	pgFlagAssumedRW uint8 = 1 << iota
	pgFlagActingRefused
)

type poolResult struct {
	pool        *pool
	err         error
	n           uint32
	data        []int32  // raw|up|acting of every PG
	off         []uint32 // 3n+1 offsets into data
	prim        []int32  // 3n primaries
	flags       []uint8  // n
	assumedRW   int
	assumedOSDs []int32                  // OSDs some result depends on, sorted
	depends     map[uint32][]AssumedRead // per PG that depends on an assumed reweight
	actingRefs  int
	approximate bool
}

func (r *poolResult) set(kind int, ps uint32) []int32 {
	i := 3*int(ps) + kind
	return r.data[r.off[i]:r.off[i+1]]
}

const chunkPGs = 512

type chunkResult struct {
	depends map[uint32][]AssumedRead
	data    []int32
	off     []uint32 // 3*len+1 relative offsets
	prim    []int32
	flags   []uint8
}

func (s *Snapshot) computePool(ctx context.Context, idx int) (*poolResult, error) {
	p := s.pools[idx]
	res := &poolResult{pool: p, n: p.pgNum}
	r, err := s.poolRule(p)
	if err != nil {
		res.err = err
		return res, nil
	}
	if set := s.crush.chooseArgsFor(p.id); set != nil {
		res.approximate = set.approximate
	}
	n := int(p.pgNum)
	chunks := (n + chunkPGs - 1) / chunkPGs
	results := make([]chunkResult, chunks)
	nw := min(s.opts.workers(), chunks)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var next atomic.Int64
	budget := s.opts.callBudget()
	errs := make([]error, nw)
	var wg sync.WaitGroup
	for wi := range nw {
		wg.Go(func() {
			w := s.newWork(p)
			var o pgOut
			for {
				c := int(next.Add(1) - 1)
				if c >= chunks {
					return
				}
				if err := ctx.Err(); err != nil {
					errs[wi] = err
					return
				}
				lo := c * chunkPGs
				hi := min(lo+chunkPGs, n)
				cr := &results[c]
				cr.off = make([]uint32, 0, 3*(hi-lo)+1)
				cr.prim = make([]int32, 0, 3*(hi-lo))
				cr.flags = make([]uint8, 0, hi-lo)
				cr.data = make([]int32, 0, (hi-lo)*3*p.size)
				cr.off = append(cr.off, 0)
				for ps := lo; ps < hi; ps++ {
					if err := s.mapPG(ctx, w, p, r, uint32(ps), &o); err != nil {
						errs[wi] = err
						cancel()
						return
					}
					if !budget.charge(w.pgDraws) {
						errs[wi] = callRefusal(p, budget.limit, fmt.Sprintf("mapping pool %q", p.name))
						cancel()
						return
					}
					cr.data = append(cr.data, o.raw...)
					cr.off = append(cr.off, uint32(len(cr.data)))
					cr.data = append(cr.data, o.up...)
					cr.off = append(cr.off, uint32(len(cr.data)))
					cr.data = append(cr.data, o.acting...)
					cr.off = append(cr.off, uint32(len(cr.data)))
					cr.prim = append(cr.prim, o.rawP, o.upP, o.actingP)
					var f uint8
					if len(o.assumed) > 0 {
						f |= pgFlagAssumedRW
						if cr.depends == nil {
							cr.depends = map[uint32][]AssumedRead{}
						}
						cr.depends[uint32(ps)] = slices.Clone(o.assumed)
					}
					if o.actingRefused {
						f |= pgFlagActingRefused
					}
					cr.flags = append(cr.flags, f)
				}
			}
		})
	}
	wg.Wait()
	// A refusal (work limit) is deterministic and cached as the pool's
	// result; the other workers then only report the internal cancellation.
	for _, e := range errs {
		var ue *UnsupportedError
		if errors.As(e, &ue) {
			res.err = e
			return res, nil
		}
	}
	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}
	total := 0
	for i := range results {
		total += len(results[i].data)
	}
	res.data = make([]int32, 0, total)
	res.off = make([]uint32, 1, 3*n+1)
	res.prim = make([]int32, 0, 3*n)
	res.flags = make([]uint8, 0, n)
	for i := range results {
		cr := &results[i]
		base := uint32(len(res.data))
		res.data = append(res.data, cr.data...)
		for _, o := range cr.off[1:] {
			res.off = append(res.off, base+o)
		}
		res.prim = append(res.prim, cr.prim...)
		res.flags = append(res.flags, cr.flags...)
	}
	for i := range results {
		for ps, reads := range results[i].depends {
			if res.depends == nil {
				res.depends = map[uint32][]AssumedRead{}
			}
			res.depends[ps] = reads
			for _, a := range reads {
				if !contains(res.assumedOSDs, a.OSD) {
					res.assumedOSDs = append(res.assumedOSDs, a.OSD)
				}
			}
		}
		results[i] = chunkResult{}
	}
	slices.Sort(res.assumedOSDs)
	for _, f := range res.flags {
		if f&pgFlagAssumedRW != 0 {
			res.assumedRW++
		}
		if f&pgFlagActingRefused != 0 {
			res.actingRefs++
		}
	}
	return res, nil
}

func (s *Snapshot) poolResult(ctx context.Context, id int64) (*poolResult, error) {
	idx, ok := s.poolIndex[id]
	if !ok {
		return nil, fmt.Errorf("%w: pool %d", ErrNotFound, id)
	}
	res, err := s.slots[idx].get(ctx, func() (*poolResult, error) { return s.computePool(ctx, idx) })
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ---- public results --------------------------------------------------------

// Mapping is the placement of one PG. Slices are copies owned by the caller.
type Mapping struct {
	PG            PGID
	Raw           []int32
	RawPrimary    int32
	Up            []int32
	UpPrimary     int32
	Acting        []int32
	ActingPrimary int32
	// ActingErr is set (R7) when the acting set cannot be computed; Acting is
	// then nil and ActingPrimary -1. Raw and Up are still exact.
	ActingErr error
	// AssumedReweight: the result depends on the reweight of an OSD that
	// does not exist and is not in the osd tree (or no tree was given); the
	// engine assumed 0. Assumed lists which OSDs and where they were read.
	// Snapshot.ConfirmAssumedReweights can confirm the value from the PG
	// states the cluster reports.
	AssumedReweight bool
	Assumed         []AssumedRead
}

// PoolMapping holds the placement of every PG of one pool. It is immutable.
type PoolMapping struct {
	r          *poolResult
	approx     bool
	unverified bool
}

// MapPool computes (or returns the cached) placement of every PG of a pool.
// A refused pool returns an *UnsupportedError.
func (s *Snapshot) MapPool(ctx context.Context, pool int64) (*PoolMapping, error) {
	r, err := s.poolResult(ctx, pool)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	return &PoolMapping{r: r, approx: r.approximate || s.poolApprox(pool), unverified: s.unverified}, nil
}

// Pool returns the pool id.
func (pm *PoolMapping) Pool() int64 { return pm.r.pool.id }

// PGCount returns pg_num.
func (pm *PoolMapping) PGCount() uint32 { return pm.r.n }

// Approximate reports float32 choose_args weights >= 256.0 or unverified
// derived edits of this pool (see Snapshot.Approximations).
func (pm *PoolMapping) Approximate() bool { return pm.approx }

// AssumedReweightPGs returns how many PGs depend on an assumed reweight.
func (pm *PoolMapping) AssumedReweightPGs() int { return pm.r.assumedRW }

// AssumedReweightOSDs returns the OSDs whose assumed reweight (0) some PG of
// this pool depends on. Empty when AssumedReweightPGs is 0.
func (pm *PoolMapping) AssumedReweightOSDs() []int32 {
	return slices.Clone(pm.r.assumedOSDs)
}

// Unverified reports that the snapshot had no osd tree (Snapshot.Unverified).
func (pm *PoolMapping) Unverified() bool { return pm.unverified }

// PG returns the placement of PG ps (0 <= ps < pg_num).
func (pm *PoolMapping) PG(ps uint32) (Mapping, error) {
	r := pm.r
	if ps >= r.n {
		return Mapping{}, fmt.Errorf("%w: pg %s (pg_num %d)", ErrNotFound, PGID{r.pool.id, ps}, r.n)
	}
	m := Mapping{
		PG:              PGID{Pool: r.pool.id, PS: ps},
		Raw:             append([]int32{}, r.set(0, ps)...),
		RawPrimary:      r.prim[3*ps],
		Up:              append([]int32{}, r.set(1, ps)...),
		UpPrimary:       r.prim[3*ps+1],
		Acting:          append([]int32{}, r.set(2, ps)...),
		ActingPrimary:   r.prim[3*ps+2],
		AssumedReweight: r.flags[ps]&pgFlagAssumedRW != 0,
		Assumed:         slices.Clone(r.depends[ps]),
	}
	if r.flags[ps]&pgFlagActingRefused != 0 {
		m.Acting = nil
		m.ActingErr = actingRefusal(r.pool, ps)
	}
	return m, nil
}

func actingRefusal(p *pool, ps uint32) error {
	e := unsupported(ReasonECOptimizedTemp, "pool %q has EC optimizations and pg_temp for this PG", p.name)
	e.Pool = p.id
	e.PG = PGID{p.id, ps}.String()
	return e
}

// MapPG computes one PG without mapping the whole pool (the pool cache is
// used when it is already filled).
func (s *Snapshot) MapPG(ctx context.Context, pg PGID) (Mapping, error) {
	idx, ok := s.poolIndex[pg.Pool]
	if !ok {
		return Mapping{}, fmt.Errorf("%w: pool %d", ErrNotFound, pg.Pool)
	}
	if r := s.slots[idx].res.Load(); r != nil {
		if r.err != nil {
			return Mapping{}, r.err
		}
		return (&PoolMapping{r: r}).PG(pg.PS)
	}
	p := s.pools[idx]
	if pg.PS >= p.pgNum {
		return Mapping{}, fmt.Errorf("%w: pg %s (pg_num %d)", ErrNotFound, pg, p.pgNum)
	}
	r, err := s.poolRule(p)
	if err != nil {
		return Mapping{}, err
	}
	var o pgOut
	if err := s.mapPG(ctx, s.newWork(p), p, r, pg.PS, &o); err != nil {
		return Mapping{}, err
	}
	m := Mapping{
		PG: pg, Raw: o.raw, RawPrimary: o.rawP, Up: o.up, UpPrimary: o.upP,
		Acting: o.acting, ActingPrimary: o.actingP, AssumedReweight: len(o.assumed) > 0,
		Assumed: o.assumed,
	}
	if o.actingRefused {
		m.Acting = nil
		m.ActingErr = actingRefusal(p, pg.PS)
	}
	return m, nil
}

// ObjectLocator names an object. Namespace and Key follow SPEC.md 2.1
// (marked source-only there); plain names are verified.
type ObjectLocator struct {
	Name      string
	Namespace string
	Key       string
	// Hash, when non-nil, is an explicit locator hash used instead of the
	// string hash.
	Hash *uint32
}

// ObjectPG returns the PG of an object in a pool (SPEC.md 2).
func (s *Snapshot) ObjectPG(pool int64, obj ObjectLocator) (PGID, error) {
	p, err := s.pool(pool)
	if err != nil {
		return PGID{}, err
	}
	if p.err != nil {
		return PGID{}, p.err
	}
	var h uint32
	if obj.Hash != nil {
		h = *obj.Hash
	} else {
		subject := obj.Name
		if obj.Key != "" {
			subject = obj.Key
		}
		var b []byte
		if obj.Namespace != "" {
			b = make([]byte, 0, len(obj.Namespace)+1+len(subject))
			b = append(b, obj.Namespace...)
			b = append(b, 0x1f)
		}
		b = append(b, subject...)
		if p.objectHash == 2 {
			h = strHashRjenkins(b)
		} else {
			h = strHashLinux(b)
		}
	}
	return PGID{Pool: pool, PS: stableMod(h, p.pgNum, pgMask(p.pgNum))}, nil
}

// LocateObject returns the PG and placement of an object.
func (s *Snapshot) LocateObject(ctx context.Context, pool int64, obj ObjectLocator) (Mapping, error) {
	pg, err := s.ObjectPG(pool, obj)
	if err != nil {
		return Mapping{}, err
	}
	return s.MapPG(ctx, pg)
}
