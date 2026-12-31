package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// A parts pass of a cluster whose runner is a cephcmd.BatchRunner reads its commands in one or two batches (one SSH
// session each) that are planned when the pass starts, instead of one session for each command. The pass itself does not
// change: it goes through its parts in the same order and asks for each command as before; run gives it the answer of
// the planned command when there is one, as soon as that command has ended, and reads the command by itself when there is
// none. A plan can therefore be wrong, or fail, or end early, and the worst it costs is a command that was read and not
// used, or one more session: never a wrong answer. Every answer keeps the time its command was read, not the time the
// pass took it.

type planKey struct{}
type labelKey struct{}

// slot is a planned command and its answer.
type slot struct {
	cmd cephcmd.AnyCommand
	key string
	// label names a read of `status` that confirms the cluster after the monitor parts ("mon") or after the manager
	// parts ("mgr"): the pass asks for it by that name, so that no other read of `status` can take its place.
	label string
	gen   uint64
	rel   cephcmd.Release

	// the state of the cluster when the batch of the slot started: an answer is at least as new as this.
	began time.Time
	after uint64
	mark  *StatusMark

	done chan struct{}
	// started is when the batch began the command, on the real clock.
	started time.Time
	out     cephcmd.Output
	err     error
	at      time.Time
	took    time.Duration
	taken   bool
	reran   bool
	// run numbers the batch that owns the slot: a slot that was given to a new batch ignores the old one.
	run int
}

// plan is the batches of one parts pass.
type plan struct {
	c      *Cluster
	br     cephcmd.BatchRunner
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	slots  []*slot
	groups [][]*slot
	// mgrEarly are the slots of the first manager parts (the placement groups and their read of `status`) when the
	// manager's commands run in a batch of their own; see Cluster.readParts.
	mgrEarly []*slot
}

// mgrEarlyReady says that the first manager parts of a pass that runs two batches are all answered.
func (p *plan) mgrEarlyReady() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.mgrEarly) == 0 {
		return false
	}
	for _, s := range p.mgrEarly {
		select {
		case <-s.done:
			if errors.Is(s.err, cephcmd.ErrNotRun) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func keyOf(v cephcmd.Vector, label string) string {
	k := strings.Join(v.Words(), "\x00")
	if label != "" {
		k = "@" + label + "\x00" + k
	}
	return k
}

// batchParallelParts is how many parts must be waiting for their first read for a pass to use two batches at once. Then
// the monitor parts and the manager parts have a session each; every other pass uses one.
const batchParallelParts = 8

// planBatch plans the batches of a pass that goes through order, or returns nil when the runner cannot batch or the pass
// reads too little to gain. It decides with the same rules as the pass itself; c.mu is taken here.
func (c *Cluster) planBatch(ctx context.Context, order []Part) *plan {
	br, ok := c.r.(cephcmd.BatchRunner)
	if !ok {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.wrong != nil || c.st.conn.State != ConnOK {
		return nil
	}
	now := c.now()
	rel := c.st.release()
	// Each group is its commands in the order of the pass, with a read of `status` planned where the pass confirms what it
	// staged: after the first parts of the group (earlyCommit) and at its end, when more was read after the first ones.
	type step struct {
		cmd   cephcmd.AnyCommand
		label string
	}
	var mon, mgr []step
	monSince, mgrSince := 0, 0
	for _, p := range order {
		s, ok := c.stepOf(p)
		if ok && !(managerPart(p) && !c.st.manager()) && c.due(p, now, s.changed, s.every) {
			for _, cmd := range c.planned(p) {
				if managerPart(p) {
					mgr = append(mgr, step{cmd: cmd})
					mgrSince++
				} else {
					mon = append(mon, step{cmd: cmd})
					monSince++
				}
			}
		}
		if label, early := earlyCommit[p]; early && c.cold {
			if managerPart(p) && mgrSince > 0 {
				mgr, mgrSince = append(mgr, step{cmd: cephcmd.Status(), label: label}), 0
			} else if !managerPart(p) && monSince > 0 {
				mon, monSince = append(mon, step{cmd: cephcmd.Status(), label: label}), 0
			}
		}
	}
	if monSince > 0 {
		mon = append(mon, step{cmd: cephcmd.Status(), label: "mon2"})
	}
	if mgrSince > 0 {
		mgr = append(mgr, step{cmd: cephcmd.Status(), label: "mgr2"})
	}
	if len(mon)+len(mgr) < 3 {
		return nil
	}
	mk := func(steps []step) []*slot {
		out := make([]*slot, len(steps))
		for i, st := range steps {
			out[i] = &slot{cmd: st.cmd, label: st.label, key: keyOf(st.cmd.ArgvFor(rel), st.label), rel: rel, gen: c.gen.Load(),
				began: now, after: c.st.statusReads, mark: c.st.statusMark(), done: make(chan struct{})}
		}
		return out
	}
	m, g := mk(mon), mk(mgr)
	var groups [][]*slot
	if c.cold {
		groups = [][]*slot{m, g}
	} else {
		groups = [][]*slot{slices.Concat(m, g)}
	}
	groups = slices.DeleteFunc(groups, func(g []*slot) bool { return len(g) == 0 })
	var early []*slot
	if c.cold {
		if i := slices.IndexFunc(g, func(s *slot) bool { return s.label == "mgr1" }); i >= 0 {
			early = g[:i+1]
		}
	}
	pctx, cancel := context.WithCancel(ctx)
	p := &plan{c: c, br: br, ctx: pctx, cancel: cancel, groups: groups, mgrEarly: early}
	for _, g := range groups {
		p.slots = append(p.slots, g...)
	}
	for _, g := range groups {
		p.start(g)
	}
	c.cancelPlan = cancel
	return p
}

// planned are the commands that reading part p is expected to run, in order. It guesses from what status says; a wrong
// guess is read for nothing or by itself later. c.mu must be held.
func (c *Cluster) planned(p Part) []cephcmd.AnyCommand {
	st := c.st
	switch p {
	case PartHealth:
		return []cephcmd.AnyCommand{cephcmd.HealthDetail()}
	case PartOSDMap:
		out := []cephcmd.AnyCommand{cephcmd.OSDDump()}
		if st.crush == nil {
			// The first read has no CRUSH dump to reuse: the dump, the CRUSH dump, the dump again for the check.
			out = append(out, cephcmd.OSDCrushDump(), cephcmd.OSDDump())
		}
		if st.status != nil && st.status.OSDMap.Epoch > 0 {
			out = append(out, cephcmd.OSDTree(st.status.OSDMap.Epoch))
		}
		return out
	case PartPGs:
		out := []cephcmd.AnyCommand{cephcmd.PGDumpBrief()}
		// The PG details are read only when the PG list shows a PG in a listed state; status says so beforehand.
		if st.status != nil && slices.ContainsFunc(st.status.PGMap.PGsByState, func(s cephcmd.StateCount) bool { return cephcmd.InPGLs(s.State) }) {
			out = append(out, cephcmd.PGLsNotClean())
		}
		return out
	case PartUsage:
		return []cephcmd.AnyCommand{cephcmd.OSDDFTree()}
	case PartPoolUsage:
		return []cephcmd.AnyCommand{cephcmd.DFDetail()}
	case PartPoolIO:
		return []cephcmd.AnyCommand{cephcmd.PoolStats()}
	case PartProgress:
		return []cephcmd.AnyCommand{cephcmd.Progress()}
	case PartMons:
		return []cephcmd.AnyCommand{cephcmd.MonDump()}
	case PartMgrs:
		return []cephcmd.AnyCommand{cephcmd.MgrDump()}
	case PartFS:
		return []cephcmd.AnyCommand{cephcmd.FSDump()}
	case PartAutoscale:
		return []cephcmd.AnyCommand{cephcmd.AutoscaleStatus()}
	case PartBalancer:
		return []cephcmd.AnyCommand{cephcmd.BalancerStatus()}
	case PartMetadata:
		return []cephcmd.AnyCommand{cephcmd.OSDMetadata()}
	// PartConfig (`config dump`) is Sensitive: it is never put in a batch, whose answers are staged in files on the node.
	case PartVersions:
		return []cephcmd.AnyCommand{cephcmd.Versions()}
	case PartDevices:
		return []cephcmd.AnyCommand{cephcmd.DeviceLs()}
	case PartCrashes:
		return []cephcmd.AnyCommand{cephcmd.CrashLs()}
	case PartLog:
		return []cephcmd.AnyCommand{cephcmd.LogLast(cephcmd.LogShort)}
	}
	return nil
}

// start runs the commands of g as one batch.
func (p *plan) start(g []*slot) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		cmds := make([]cephcmd.AnyCommand, len(g))
		for i, s := range g {
			cmds[i] = s.cmd
		}
		delivered := make([]bool, len(g))
		prev := time.Now()
		rel := g[0].rel
		p.mu.Lock()
		runs := make([]int, len(g))
		for i, s := range g {
			runs[i] = s.run
		}
		p.mu.Unlock()
		finish := func(i int, out cephcmd.Output, err error, took time.Duration) {
			s := g[i]
			p.mu.Lock()
			defer p.mu.Unlock()
			if s.run != runs[i] || delivered[i] {
				return
			}
			delivered[i] = true
			s.out, s.err, s.at, s.took = out, err, p.c.now(), took
			s.started = time.Now().Add(-took)
			close(s.done)
		}
		err := cephcmd.ExecBatch(p.ctx, p.br, rel, cmds, func(i int, out cephcmd.Output, err error) {
			finish(i, out, err, time.Since(prev))
			prev = time.Now()
		})
		for i := range g {
			if err != nil {
				finish(i, cephcmd.Output{}, err, 0)
			} else {
				finish(i, cephcmd.Output{}, cephcmd.ErrNotRun, 0)
			}
		}
	}()
}

// take gives the pass the answer of the planned command with this key, waiting for it. It returns nil when there is
// none to use: nothing planned under that key, the command was not run, or the cluster was changed since the plan was made.
func (p *plan) take(ctx context.Context, key string) *slot {
	p.mu.Lock()
	var s *slot
	for _, c := range p.slots {
		if !c.taken && c.key == key {
			s, c.taken = c, true
			break
		}
	}
	p.mu.Unlock()
	if s == nil {
		return nil
	}
	for {
		select {
		case <-s.done:
		case <-ctx.Done():
			return nil
		}
		p.mu.Lock()
		err, again := s.err, false
		if errors.Is(err, cephcmd.ErrNotRun) && !s.reran && p.ctx.Err() == nil {
			again = p.rerun(s)
		}
		p.mu.Unlock()
		if !again {
			break
		}
	}
	if errors.Is(s.err, cephcmd.ErrNotRun) || s.gen != p.c.gen.Load() {
		return nil
	}
	if s.err != nil && p.ctx.Err() != nil && ctx.Err() == nil {
		// the plan was ended (a change was made): the command is read by itself
		return nil
	}
	return s
}

// rerun starts a new batch with s and the commands after it in its batch that were not run: a command that hit its limit
// ends a batch, and the rest does not wait for another. p.mu must be held.
func (p *plan) rerun(s *slot) bool {
	for _, g := range p.groups {
		i := slices.Index(g, s)
		if i < 0 {
			continue
		}
		var rest []*slot
		for _, r := range g[i:] {
			if r.taken && r != s || !errors.Is(r.err, cephcmd.ErrNotRun) {
				continue
			}
			r.reran, r.err, r.done = true, nil, make(chan struct{})
			r.run++
			rest = append(rest, r)
		}
		if len(rest) == 0 {
			return false
		}
		// the new batch is a group of its own, so that it can be run again once, never more
		p.groups = append(p.groups, rest)
		p.start(rest)
		return true
	}
	return false
}

// close ends the batches that still run, and returns when no command of the plan runs on the node.
func (p *plan) close() {
	p.cancel()
	p.wg.Wait()
	p.c.mu.Lock()
	p.c.cancelPlan = nil
	p.c.mu.Unlock()
}

// planOf is the plan of the pass that ctx belongs to, if any.
func planOf(ctx context.Context) *plan {
	p, _ := ctx.Value(planKey{}).(*plan)
	return p
}

// run reads a command as cephcmd.Run does. In a pass with a plan, the answer of the planned command is used when there
// is one; the slot is returned then, with the times of the read.
func run[T any](c *Cluster, ctx context.Context, rel cephcmd.Release, cmd cephcmd.Command[T]) (T, []byte, *slot, error) {
	if p := planOf(ctx); p != nil {
		label, _ := ctx.Value(labelKey{}).(string)
		// A read of `status` that is not one of the commits of the pass is the status lane's: never a planned one.
		if cmd.Name() != cephcmd.CmdStatus || label != "" {
			if s := p.take(ctx, keyOf(cmd.ArgvFor(rel), label)); s != nil {
				if s.err != nil {
					var z T
					return z, nil, s, s.err
				}
				v, err := cmd.Decode(s.out.Stdout)
				if err != nil {
					var z T
					return z, nil, s, err
				}
				return v, s.out.Stdout, s, nil
			}
		}
	}
	v, raw, err := cephcmd.Run(ctx, c.r, rel, cmd)
	return v, raw, nil, err
}
