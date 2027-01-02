package plugin

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// The guarded changes: set and clear six cluster flags, mark OSDs out and in, and remove the upmap entries that name
// OSDs that do not exist. They are offered only on a connection whose entry in the plugin's own cluster file says
// `changes: true` (Spec.Changes); the runner refuses them on any other, whatever asks.
//
// Every change has a dry run that says what it does, in words and numbers, with the blockers that make the plugin
// refuse it, and a revision: a hash of the facts the dry run used. A run needs that revision, reads the facts again
// with a direct `osd dump` right before the write and writes nothing when they changed; it reads them once more after
// the write and says the outcome: refused (nothing was changed, proven), done (the read after shows the change), or
// not known. What changes between the read before and the monitor's own processing of the command (one SSH round trip)
// is not caught: Ceph takes no condition with these commands.

// Action ids.
const (
	actionSetFlag        = "set-flag"
	actionUnsetFlag      = "unset-flag"
	actionOutOSDs        = "out-osds"
	actionInOSDs         = "in-osds"
	actionRemoveLeftover = "remove-upmap-leftovers"
	actionOSDOut         = "out"
	actionOSDIn          = "in"
	// actionPlanChange is the read that a page of the plugin asks for its review sheet: the dry run with its numbers
	// and the revision, which the host's own preview does not hand to a page.
	actionPlanChange = "plan_change"

	// changeTimeout bounds a run: the read before, the write, the read after.
	changeTimeout = 2 * time.Minute
	// afterTimeout bounds the read after a write, also when the caller went away: the outcome is read in any case.
	afterTimeout = 45 * time.Second
	// maxUpmapRemovals bounds the entries one run removes.
	maxUpmapRemovals = 64
)

var flagNames = func() []string {
	out := make([]string, len(cephcmd.ChangeFlags))
	for i, f := range cephcmd.ChangeFlags {
		out[i] = string(f)
	}
	return out
}()

func changeDescriptor(id, label, icon, description string, scope sdkaction.Scope, params *sdkaction.Schema, confirm *sdkaction.Confirmation, reversedBy string) sdkaction.Descriptor {
	if params.Properties == nil {
		params.Properties = map[string]sdkaction.SchemaProperty{}
	}
	params.Properties["revision"] = sdkaction.SchemaProperty{Type: sdkaction.SchemaString, MinLength: new(uint64(1)),
		Description: "The revision of the dry run that the person saw. The change runs only while the cluster is still as it was then."}
	params.AdditionalProperties = new(false)
	return sdkaction.Descriptor{
		ID: id, Label: label, Icon: icon, Description: description, Scope: scope, Effect: sdkaction.EffectWrite,
		ParamsSchema: params, Preview: sdkaction.PreviewDryRun, Confirmation: confirm, ReversedBy: reversedBy, Group: "changes",
		DeadlineSeconds: uint32(changeTimeout / time.Second),
		// A person decides each change; no agent is offered one.
		Presentation: &sdkaction.Presentation{Agent: new(false), Palette: new(false)},
	}
}

func flagSchema() *sdkaction.Schema {
	return &sdkaction.Schema{Properties: map[string]sdkaction.SchemaProperty{
		"flag": {Type: sdkaction.SchemaString, Enum: flagNames, Description: "The cluster flag."},
	}, Required: []string{"flag"}}
}

func osdsSchema() *sdkaction.Schema {
	return &sdkaction.Schema{Properties: map[string]sdkaction.SchemaProperty{
		"osds": {Type: sdkaction.SchemaArray, Description: "Ids of the OSDs, such as 3 for osd.3.",
			Items: &sdkaction.SchemaProperty{Type: sdkaction.SchemaInteger, Minimum: sdkaction.Number("0")}},
	}, Required: []string{"osds"}}
}

// clusterChanges and osdChanges are the change actions of the two types.
func clusterChanges() []sdkaction.Descriptor {
	return []sdkaction.Descriptor{
		changeDescriptor(actionSetFlag, "Set a flag", "flag", "Sets one cluster flag of a maintenance: noout, norebalance, nobackfill, norecover, noscrub or nodeep-scrub. The dry run says what stops and what no longer protects.",
			sdkaction.ScopeInstance, flagSchema(), &sdkaction.Confirmation{Title: "Set a flag on {name}?", Label: "Set flag", Message: "The flag stays set until somebody clears it."}, actionUnsetFlag),
		changeDescriptor(actionUnsetFlag, "Clear a flag", "flag-off", "Clears one of the six cluster flags of a maintenance. The dry run says since when it is set and what starts again.",
			sdkaction.ScopeInstance, flagSchema(), &sdkaction.Confirmation{Title: "Clear a flag on {name}?", Label: "Clear flag", Message: "Somebody may have set it for a reason."}, actionSetFlag),
		changeDescriptor(actionOutOSDs, "Mark OSDs out", "log-out", "Marks OSDs out: Ceph moves their data to other OSDs. The dry run says how much moves, which OSDs fill up and which groups cannot be placed; the plugin refuses an out that would stop I/O or fill an OSD.",
			sdkaction.ScopeInstance, osdsSchema(), &sdkaction.Confirmation{Title: "Mark OSDs of {name} out?", Label: "Mark out", Message: "Data moves until the OSDs are empty."}, actionInOSDs),
		changeDescriptor(actionInOSDs, "Mark OSDs in", "log-in", "Marks OSDs in: Ceph moves data back to them. The dry run says how much moves.",
			sdkaction.ScopeInstance, osdsSchema(), &sdkaction.Confirmation{Title: "Mark OSDs of {name} in?", Label: "Mark in", Message: "Data moves to the OSDs."}, actionOutOSDs),
		changeDescriptor(actionRemoveLeftover, "Remove leftover upmap entries", "eraser", "Removes the upmap entries of the OSD map that name OSDs that do not exist and are proven to have no effect. Others are listed and kept.",
			sdkaction.ScopeInstance, &sdkaction.Schema{}, &sdkaction.Confirmation{Title: "Remove leftover upmap entries of {name}?", Label: "Remove", Message: "Ceph does not take such entries back."}, ""),
	}
}

func osdChanges() []sdkaction.Descriptor {
	return []sdkaction.Descriptor{
		changeDescriptor(actionOSDOut, "Mark out", "log-out", "Marks this OSD out: Ceph moves its data to other OSDs. The dry run says how much moves; the plugin refuses an out that would stop I/O or fill an OSD.",
			sdkaction.ScopeInstance, &sdkaction.Schema{}, &sdkaction.Confirmation{Title: "Mark {name} out?", Label: "Mark out", Message: "Data moves until the OSD is empty."}, actionOSDIn),
		changeDescriptor(actionOSDIn, "Mark in", "log-in", "Marks this OSD in: Ceph moves data back to it. The dry run says how much moves.",
			sdkaction.ScopeInstance, &sdkaction.Schema{}, &sdkaction.Confirmation{Title: "Mark {name} in?", Label: "Mark in", Message: "Data moves to the OSD."}, actionOSDOut),
	}
}

// planDescriptor is the read of the review sheet of the plugin's pages. It changes nothing; it says that changes are
// off on a connection without the opt-in.
func planDescriptor() sdkaction.Descriptor {
	return sdkaction.Descriptor{
		ID: actionPlanChange, Label: "Plan a change", Icon: "clipboard-list", Scope: sdkaction.ScopeConnection, Effect: sdkaction.EffectRead,
		Description: "Says what a guarded change of the cluster would do, and the revision a run needs. Nothing is changed.",
		ParamsSchema: &sdkaction.Schema{Properties: map[string]sdkaction.SchemaProperty{
			"action": {Type: sdkaction.SchemaString, Enum: []string{actionSetFlag, actionUnsetFlag, actionOutOSDs, actionInOSDs, actionRemoveLeftover}},
			"flag":   flagSchema().Properties["flag"],
			"osds":   osdsSchema().Properties["osds"],
		}, Required: []string{"action"}, AdditionalProperties: new(false)},
		OutputSchema: actionSchemaOf(reflect.TypeFor[planOutput]()),
		Presentation: &sdkaction.Presentation{Agent: new(false), Palette: new(false)},
	}
}

// resolveRegistration adds the change actions to the Cluster and OSD types of a started connection that opted in.
// Every other type, and every connection without the opt-in, gets none.
func (p *provider) resolveRegistration(ctx context.Context, route resource.AccessRoute, typ string) (resource.Registration[session], error) {
	r := resource.Registration[session]{Type: typ, Connection: route.Connection}
	s, ok := p.sessions.get(route.Connection)
	if !ok || p.optIn(ctx, s) != nil {
		if typ == typeCluster {
			r.Actions = append(acceptDescriptors(), brokerDescriptors()...)
			r.Action = func(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
				if isBrokerAction(req.Action) {
					return s.runBrokerActionOnCluster(ctx, req)
				}
				return p.runClusterAction(ctx, s, req)
			}
		}
		return r, nil
	}
	switch typ {
	case typeCluster:
		// The cluster keeps its accepted risks and the broker section's actions beside the changes: one registration
		// holds all.
		r.Actions = append(append(acceptDescriptors(), brokerDescriptors()...), clusterChanges()...)
		r.Action = func(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
			if isAcceptAction(req.Action) {
				return p.runClusterAction(ctx, s, req)
			}
			if isBrokerAction(req.Action) {
				return s.runBrokerActionOnCluster(ctx, req)
			}
			return p.runChange(ctx, s, req)
		}
	case typeOSD:
		r.Actions = osdChanges()
		r.Action = p.runChange
	default:
		return r, nil
	}
	r.PreviewAction, r.PinsRevision = p.previewChange, true
	return r, nil
}

// isAcceptAction says whether id is an action of the accepted risks.
func isAcceptAction(id string) bool {
	return slices.ContainsFunc(acceptDescriptors(), func(d sdkaction.Descriptor) bool { return d.ID == id })
}

// changeRequest is a change as a request names it.
type changeRequest struct {
	action   string
	flag     cephcmd.Flag
	osds     []int32
	revision string
}

func (c changeRequest) out() bool { return c.action == actionOutOSDs }

// requestKey is the change in one form: the action of the cluster (the out and in of an OSD record are those of the
// cluster), the flag, the sorted ids. The removal of upmap leftovers names its entries in the facts.
func (c changeRequest) requestKey() string {
	switch c.action {
	case actionSetFlag, actionUnsetFlag:
		return c.action + " " + string(c.flag)
	case actionOutOSDs, actionInOSDs:
		return c.action + " " + idsText(c.osds)
	}
	return c.action
}

// readChange reads the action and its input. An OSD action names its OSD by the record.
func readChange(req resource.ActionRequest) (changeRequest, error) {
	c := changeRequest{action: req.Action}
	switch req.Action {
	case actionSetFlag, actionUnsetFlag:
		params, err := parameters(req.Input, "flag", "revision")
		if err != nil {
			return c, err
		}
		f, err := textParam(params, "flag", true, 32)
		if err != nil {
			return c, err
		}
		if !slices.Contains(cephcmd.ChangeFlags, cephcmd.Flag(f)) {
			return c, invalidInput("flag", "Must be one of "+strings.Join(flagNames, ", ")+".")
		}
		c.flag = cephcmd.Flag(f)
		c.revision, err = textParam(params, "revision", false, sdkaction.MaxRevisionBytes)
		return c, err
	case actionOutOSDs, actionInOSDs:
		params, err := parameters(req.Input, "osds", "revision")
		if err != nil {
			return c, err
		}
		ids, err := listParam(params, "osds", cephcmd.MaxChangeOSDs, wholeNumber)
		if err != nil {
			return c, err
		}
		if c.osds, err = cephcmd.ChangeIDs(ids); err != nil {
			return c, invalidInput("osds", "Name 1 to "+strconv.Itoa(cephcmd.MaxChangeOSDs)+" distinct OSDs.")
		}
		c.revision, err = textParam(params, "revision", false, sdkaction.MaxRevisionBytes)
		return c, err
	case actionOSDOut, actionOSDIn:
		params, err := parameters(req.Input, "revision")
		if err != nil {
			return c, err
		}
		id, ok := osdOfName(req.Reference.Address.ID)
		if !ok {
			return c, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This is not an OSD of the cluster."}
		}
		c.osds = []int32{id}
		c.action = map[string]string{actionOSDOut: actionOutOSDs, actionOSDIn: actionInOSDs}[req.Action]
		c.revision, err = textParam(params, "revision", false, sdkaction.MaxRevisionBytes)
		return c, err
	case actionRemoveLeftover:
		params, err := parameters(req.Input, "revision")
		if err != nil {
			return c, err
		}
		c.revision, err = textParam(params, "revision", false, sdkaction.MaxRevisionBytes)
		return c, err
	}
	return c, &resource.ResourceOperationError{Code: "UNSUPPORTED", Title: "Unknown action", Message: "The action " + req.Action + " is not a change of this plugin."}
}

func osdOfName(name string) (int32, bool) {
	n, ok := strings.CutPrefix(name, "osd.")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(n, 10, 32)
	return int32(id), err == nil && id >= 0 && strconv.FormatInt(id, 10) == n
}

// optIn reads the entry of the connection from its file as it is now: a change is offered, planned and run only while
// the entry still says changes: true, with the change user the connection started with. A file that cannot be read,
// or no longer lists the cluster, refuses too. Nothing is sent before it answers.
func (p *provider) optIn(ctx context.Context, s *session) error {
	if !s.spec.Changes {
		return changesOff(s)
	}
	if why := p.optedOut(ctx, s); why != "" {
		return resource.WriteRefused(&resource.ResourceOperationError{Code: "FORBIDDEN", Title: "Changes are off", Message: why + " Nothing was changed."})
	}
	return nil
}

// optedOut is why a connection that started with changes: true takes no change now, or "": the kill switch, or its
// entry in the file as it is now. The gate asks it again right before each write.
func (p *provider) optedOut(ctx context.Context, s *session) string {
	if cephgate.Off() {
		return "Changes are turned off on this computer: " + cephgate.OffVariable + " is set."
	}
	conn, err := p.GetConnection(ctx, s.spec.ID)
	if err != nil {
		return "The connection could not be found again, so its opt-in to changes is not known."
	}
	f, err := p.files()
	if err != nil {
		return "The settings of the plugin could not be read, so the opt-in to changes is not known."
	}
	now, err := connections.Resolve(f, conn)
	switch {
	case err != nil:
		return "The entry of this connection in " + s.spec.File + " could not be read now (" + err.Error() + "), so the opt-in to changes is not known."
	case !now.Changes:
		return "The entry of this connection in " + s.spec.File + " no longer says changes: true."
	case now.Run.Mode != s.spec.Run.Mode || changeUser(now) != changeUser(s.spec):
		return "The entry of this connection in " + s.spec.File + " now runs changes as " + changeUser(now) + ", and the connection started with " + changeUser(s.spec) + ": reconnect it."
	}
	return ""
}

// changeUser is the cephx user that runs the changes of a connection.
func changeUser(spec connections.Spec) string {
	switch {
	case spec.Run.ChangeUser != "":
		return spec.Run.ChangeUser
	case spec.Run.User != "":
		return spec.Run.User
	}
	return "client.admin"
}

// changesOff is the refusal of a change on a connection without the opt-in. Nothing was sent.
func changesOff(s *session) error {
	return resource.WriteRefused(&resource.ResourceOperationError{Code: "FORBIDDEN", Title: "Changes are off",
		Message: "This connection does not offer changes: its entry in the Ceph cluster file (" + s.spec.File + ") does not say changes: true. Nothing was changed."})
}

// ---- pinned facts ------------------------------------------------------------

// facts are what a change depends on, in one form whether they come from the snapshot or from a direct `osd dump`,
// and the change itself: the revision of a dry run is their hash, so it passes only a run of the same change. The OSD map epoch is not among them: every finished backfill makes a new
// one. Nor are upmap entries other than those a removal names, nor pg_temp: the balancer and backfill change them all
// the time.
type facts struct {
	// Request is the change: its action and its parameters in one form (requestKey).
	Request string   `json:"request"`
	FSID    string   `json:"fsid"`
	Flags   []string `json:"flags"`
	Crush   string   `json:"crush,omitempty"`
	Ratios  string   `json:"ratios,omitempty"`
	// OSDs are "id uuid up in destroyed reweight" of every existing OSD: the uuid tells an OSD made again under its id.
	OSDs []string `json:"osds,omitempty"`
	// Pools are "id size min_size rule pg_num pgp_num".
	Pools []string `json:"pools,omitempty"`
	// Upmaps are "table pgid osds" of the entries a removal names, with "absent" for one that is gone.
	Upmaps []string `json:"upmaps,omitempty"`
}

func (f facts) revision() string {
	raw, _ := json.Marshal(f)
	sum := sha256.Sum256(raw)
	return "c1:" + hex.EncodeToString(sum[:16])
}

func osdFact(id int32, uuid string, up, in, destroyed bool, reweight float64) string {
	return fmt.Sprintf("osd.%d uuid=%s up=%t in=%t destroyed=%t reweight=%.5f", id, uuid, up, in, destroyed, reweight)
}

func poolFact(id int64, size, minSize int, rule int64, pgNum, pgpNum uint32) string {
	return fmt.Sprintf("pool %d size=%d min_size=%d rule=%d pg_num=%d pgp_num=%d", id, size, minSize, rule, pgNum, pgpNum)
}

func ratiosFact(full, backfill, near float64) string {
	return fmt.Sprintf("full=%.4f backfillfull=%.4f nearfull=%.4f", full, backfill, near)
}

func upmapFact(table, pg string, osds []int32, present bool) string {
	if !present {
		return table + " " + pg + " absent"
	}
	words := make([]string, len(osds))
	for i, o := range osds {
		words[i] = strconv.Itoa(int(o))
	}
	return table + " " + pg + " [" + strings.Join(words, " ") + "]"
}

// what a kind of change pins.
type pinKind int

const (
	pinFlags pinKind = iota
	pinOSDs
	pinUpmaps
)

func factsOfSnapshot(snap *cluster.Snapshot, kind pinKind, entries []upmapRef) facts {
	f := facts{FSID: snap.FSID, Flags: nonNil(slices.Clone(snap.Flags))}
	if kind == pinFlags {
		return f
	}
	if snap.CrushVersion != nil {
		f.Crush = strconv.FormatUint(*snap.CrushVersion, 10)
	}
	if snap.Ratios != nil {
		f.Ratios = ratiosFact(snap.Ratios.Full, snap.Ratios.BackfillFull, snap.Ratios.NearFull)
	}
	for _, o := range snap.OSDs {
		if !o.Exists {
			continue
		}
		w := 0.0
		if o.Reweight != nil {
			w = *o.Reweight
		}
		f.OSDs = append(f.OSDs, osdFact(o.ID, o.UUID, o.Up, o.In, o.Destroyed, w))
	}
	for _, p := range snap.Pools {
		f.Pools = append(f.Pools, poolFact(p.ID, p.Size, p.MinSize, p.CrushRule, p.PGNum, p.PGPNum))
	}
	if kind == pinUpmaps {
		ps := snap.Placement()
		for _, e := range entries {
			osds, ok := ps.UpmapEntry(e.pg, e.table)
			f.Upmaps = append(f.Upmaps, upmapFact(e.table, e.pg.String(), osds, ok))
		}
	}
	return f
}

// dumpUpmaps are the upmap tables of a raw `osd dump`.
type dumpUpmaps struct {
	Upmap []struct {
		PGID string  `json:"pgid"`
		OSDs []int32 `json:"osds"`
	} `json:"pg_upmap"`
	Items []struct {
		PGID     string `json:"pgid"`
		Mappings []struct {
			From int32 `json:"from"`
			To   int32 `json:"to"`
		} `json:"mappings"`
	} `json:"pg_upmap_items"`
	Primaries []struct {
		PGID    string `json:"pgid"`
		Primary int32  `json:"primary_osd"`
	} `json:"pg_upmap_primaries"`
}

func (d dumpUpmaps) entry(table, pg string) ([]int32, bool) {
	switch table {
	case "pg_upmap":
		for _, e := range d.Upmap {
			if e.PGID == pg {
				return e.OSDs, true
			}
		}
	case "pg_upmap_items":
		for _, e := range d.Items {
			if e.PGID == pg {
				var out []int32
				for _, m := range e.Mappings {
					out = append(out, m.From, m.To)
				}
				return out, true
			}
		}
	case "pg_upmap_primaries":
		for _, e := range d.Primaries {
			if e.PGID == pg {
				return []int32{e.Primary}, true
			}
		}
	}
	return nil, false
}

func factsOfDump(d *cephcmd.OSDDumpReport, raw []byte, kind pinKind, entries []upmapRef) (facts, error) {
	f := facts{FSID: d.FSID, Flags: nonNil(slices.Clone(d.Flags))}
	if kind == pinFlags {
		return f, nil
	}
	if d.CrushVersion != nil {
		f.Crush = strconv.FormatUint(*d.CrushVersion, 10)
	}
	if d.FullRatio != 0 || d.BackfillFullRatio != 0 || d.NearFullRatio != 0 {
		f.Ratios = ratiosFact(d.FullRatio, d.BackfillFullRatio, d.NearFullRatio)
	}
	for _, o := range d.OSDs {
		if !slices.Contains(o.State, "exists") {
			continue
		}
		f.OSDs = append(f.OSDs, osdFact(o.ID, o.UUID, o.Up, o.In, slices.Contains(o.State, "destroyed"), o.Weight))
	}
	for _, p := range d.Pools {
		f.Pools = append(f.Pools, poolFact(p.ID, p.Size, p.MinSize, p.CrushRule, p.PGNum, p.PGPNum))
	}
	if kind == pinUpmaps {
		var u dumpUpmaps
		if err := json.Unmarshal(raw, &u); err != nil {
			return f, err
		}
		for _, e := range entries {
			osds, ok := u.entry(e.table, e.pg.String())
			f.Upmaps = append(f.Upmaps, upmapFact(e.table, e.pg.String(), osds, ok))
		}
	}
	return f, nil
}

// differences says in words what changed between the facts of a dry run and those read now, at most a few.
func differences(was, now facts) []string {
	var out []string
	if was.FSID != now.FSID {
		return []string{"the connection reaches another cluster (fsid " + now.FSID + ")"}
	}
	if !slices.Equal(was.Flags, now.Flags) {
		out = append(out, "the flags were ["+strings.Join(was.Flags, ",")+"], now ["+strings.Join(now.Flags, ",")+"]")
	}
	if was.Crush != now.Crush {
		out = append(out, "the CRUSH map changed (version "+was.Crush+" to "+now.Crush+")")
	}
	if was.Ratios != now.Ratios {
		out = append(out, "the full ratios changed")
	}
	for _, pair := range []struct {
		name     string
		was, now []string
	}{{"", was.OSDs, now.OSDs}, {"", was.Pools, now.Pools}, {"", was.Upmaps, now.Upmaps}} {
		for _, w := range pair.was {
			if !slices.Contains(pair.now, w) {
				id := strings.Fields(w)[0]
				if strings.HasPrefix(w, "pool ") || strings.HasPrefix(w, "pg_") {
					id = strings.Join(strings.Fields(w)[:2], " ")
				}
				i := slices.IndexFunc(pair.now, func(n string) bool { return strings.HasPrefix(n, id+" ") })
				if i < 0 {
					out = append(out, id+" is gone")
				} else {
					out = append(out, "was "+w+", now "+pair.now[i])
				}
			}
		}
		for _, n := range pair.now {
			id := strings.Join(strings.Fields(n)[:min(2, len(strings.Fields(n)))], " ")
			if strings.HasPrefix(n, "osd.") {
				id = strings.Fields(n)[0]
			}
			if !slices.ContainsFunc(pair.was, func(w string) bool { return strings.HasPrefix(w, id+" ") }) {
				out = append(out, id+" is new")
			}
		}
	}
	if len(out) > 4 {
		out = append(out[:4], fmt.Sprintf("%d more", len(out)-4))
	}
	return out
}

// ---- plans -----------------------------------------------------------------

// upmapRef names one upmap entry.
type upmapRef struct {
	table string
	pg    placement.PGID
}

// plan is a change as its dry run computed it.
type plan struct {
	req  changeRequest
	kind pinKind
	// facts are those of the snapshot the dry run used; revision their hash.
	facts    facts
	revision string
	changes  []sdkaction.Change
	warnings []string
	blockers []string
	// writes are the writes, in order; only the change gate sends them.
	writes  []cephgate.Write
	entries []upmapRef
	// detail is the computation behind it, for the review sheet.
	detail any
	// snap and check are those the dry run used: the read after a run judges a change by somebody else with them.
	snap  *cluster.Snapshot
	check *analysis.PlacementCheck
}

// planOutput is the answer of the plan read and of a finished change: what a page shows.
type planOutput struct {
	Action   string   `json:"action"`
	Revision string   `json:"revision,omitempty"`
	Warnings []string `json:"warnings"`
	Blockers []string `json:"blockers"`
	Changes  []string `json:"changes"`
	Detail   any      `json:"detail,omitempty"`
}

func (pl *plan) preview() sdkaction.Preview {
	p := sdkaction.Preview{Changes: pl.changes, Warnings: []string{}, Blockers: []string{}, Revision: pl.revision}
	for _, w := range pl.warnings {
		if len(p.Warnings) == sdkaction.MaxPreviewWarnings-1 && len(pl.warnings) > sdkaction.MaxPreviewWarnings {
			p.Warnings = append(p.Warnings, fmt.Sprintf("%d more notes: open the plugin's review for all of them.", len(pl.warnings)-len(p.Warnings)))
			break
		}
		p.Warnings = append(p.Warnings, previewText(w))
	}
	for _, b := range pl.blockers {
		if len(p.Blockers) == sdkaction.MaxPreviewBlockers {
			break
		}
		p.Blockers = append(p.Blockers, previewText(b))
	}
	if len(p.Changes) > sdkaction.MaxPreviewChanges {
		p.Changes = p.Changes[:sdkaction.MaxPreviewChanges]
	}
	if len(p.Blockers) > 0 {
		// A dry run that is refused pins nothing.
		p.Revision = ""
	}
	return p
}

// previewText is a line within the bound of a warning or a blocker.
func previewText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= sdkaction.MaxPreviewTextBytes {
		return s
	}
	n := sdkaction.MaxPreviewTextBytes - len("…")
	for n > 0 && s[n]&0xc0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}

func quoted(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func (s *session) release(snap *cluster.Snapshot) cephcmd.Release {
	return cephcmd.Release(snap.Release.Major)
}

// deploymentNote says what else can undo a change of this kind on this cluster.
func deploymentNote(s *session, snap *cluster.Snapshot, kind pinKind) string {
	switch {
	case s.spec.Run.Mode == connections.RunRook && kind == pinUpmaps:
		return "Rook's operator manages this cluster: it can enable the balancer, which writes upmap entries of its own."
	case s.spec.Run.Mode == connections.RunRook:
		return "Rook's operator manages this cluster and can revert this: it sets and clears flags such as noout itself during updates and OSD restarts."
	case s.spec.Run.Mode == connections.RunCephadm && kind == pinOSDs:
		return "cephadm marks OSDs out and in itself while it removes or replaces them (ceph orch osd rm); it can revert this."
	case s.spec.Run.Mode == connections.RunCephadm:
		return "cephadm sets and clears flags itself during upgrades and host maintenance; it can revert this."
	case kind == pinUpmaps && snap.Balancer != nil && snap.Balancer.Active:
		return "The balancer is on (mode " + snap.Balancer.Mode + "): it rewrites upmap entries of its own, never those for OSDs that do not exist."
	case kind == pinUpmaps:
		return "The balancer, when someone turns it on in upmap mode, writes upmap entries of its own."
	}
	return "Other tools can undo this: Proxmox VE's Ceph panel has the same flags and In and Out buttons, and so do cephadm and the ceph command."
}

var flagStops = map[cephcmd.Flag]string{
	cephcmd.FlagNoOut:       "Ceph no longer marks down OSDs out, so it does not rebuild their data elsewhere. Good for a planned restart; in a real failure the data keeps fewer copies until the flag is cleared.",
	cephcmd.FlagNoRebalance: "Ceph no longer moves data that is only misplaced (healthy, not where CRUSH wants it). Missing copies are still rebuilt.",
	cephcmd.FlagNoBackfill:  "Backfill stops: placement groups that need a whole copy wait, degraded ones too, and keep fewer copies meanwhile.",
	cephcmd.FlagNoRecover:   "Recovery and backfill stop: no data moves, missing copies are not rebuilt (backfill runs in the recovery queue), and data keeps fewer copies until the flag is cleared.",
	cephcmd.FlagNoScrub:     "Scrubs stop: copies that differ are no longer found.",
	cephcmd.FlagNoDeepScrub: "Deep scrubs stop: data damaged on a disk (bit rot) is no longer found.",
}

// operatorFlags are the cluster flags that a person sets and clears.
var operatorFlags = map[string]bool{"noout": true, "norebalance": true, "nobackfill": true, "norecover": true, "noscrub": true, "nodeep-scrub": true,
	"pause": true, "pauserd": true, "pausewr": true, "noup": true, "nodown": true, "noin": true, "notieragent": true, "noautoscale": true}

func flagSince(snap *cluster.Snapshot, f string) string {
	if at, ok := snap.Times.Flags[f]; ok {
		return "since " + at.UTC().Format(time.RFC3339) + " (cluster log)"
	}
	if at, ok := snap.Times.Seen["flag:"+f]; ok {
		return "first seen by this connection at " + at.UTC().Format(time.RFC3339)
	}
	return "since a time the cluster log does not say"
}

func (s *session) planFlag(ctx context.Context, snap *cluster.Snapshot, req changeRequest) (*plan, error) {
	set := req.action == actionSetFlag
	f := string(req.flag)
	pl := &plan{req: req, kind: pinFlags}
	isSet := slices.Contains(snap.Flags, f)
	if !snap.Part(cluster.PartOSDMap).HasData() || snap.Part(cluster.PartOSDMap).State != cluster.StateOK {
		pl.blockers = append(pl.blockers, "The OSD map is not current ("+string(snap.Part(cluster.PartOSDMap).State)+"): whether the flag is set is not known.")
	}
	var cmd cephgate.Write
	var err error
	if set {
		cmd, err = cephgate.SetFlag(req.flag)
		if isSet {
			pl.blockers = append(pl.blockers, f+" is set already ("+flagSince(snap, f)+").")
		}
		pl.changes = append(pl.changes, sdkaction.Change{Path: "/flags/" + f, Op: sdkaction.ChangeAdd, After: "true"})
		pl.warnings = append(pl.warnings, flagStops[req.flag])
		if req.flag == cephcmd.FlagNoOut {
			var down []int32
			for _, o := range snap.OSDs {
				if o.Exists && !o.Up && o.In {
					down = append(down, o.ID)
				}
			}
			if len(down) > 0 {
				pl.warnings = append(pl.warnings, analysisIDs(down)+" are down now: their data is not rebuilt elsewhere while the flag is set.")
			}
		}
	} else {
		cmd, err = cephgate.UnsetFlag(req.flag)
		if !isSet {
			pl.blockers = append(pl.blockers, f+" is not set.")
		} else {
			pl.warnings = append(pl.warnings, f+" is set, "+flagSince(snap, f)+". Somebody may have set it for a reason, such as a maintenance that is not over.")
		}
		pl.changes = append(pl.changes, sdkaction.Change{Path: "/flags/" + f, Op: sdkaction.ChangeRemove, Before: "true"})
		switch req.flag {
		case cephcmd.FlagNoOut:
			_, check, cerr := s.placementCheck(ctx)
			if cerr != nil {
				check = nil
			}
			r := analysis.ReleaseNoOut(ctx, snap, check)
			pl.detail = r
			if len(r.DownIn) > 0 {
				text := fmt.Sprintf("%s are down and in: Ceph marks %d of them out %s after they went down", analysisIDs(r.DownIn), r.Automatic, r.After)
				if r.BytesMove != nil {
					bytes := "about " + analysis.HumanBytes(*r.BytesMove)
					if h := r.BytesMoveHigh; h != nil && *h > *r.BytesMove {
						bytes += ", at most " + analysis.HumanBytes(*h) + ","
					}
					text += fmt.Sprintf(", and %s moves in %d placement groups", bytes, r.PGsMove)
				}
				pl.warnings = append(pl.warnings, text+".")
				pl.warnings = append(pl.warnings, r.Reasons...)
				// What Ceph marks out fills the others as an out does: judged by the upper estimate.
				if r.Automatic > 0 {
					pl.blockers = append(pl.blockers, r.FillBlockers...)
					pl.warnings = append(pl.warnings, r.FillWarnings...)
				}
			}
		case cephcmd.FlagNoRebalance, cephcmd.FlagNoBackfill, cephcmd.FlagNoRecover:
			if rc := snap.Recovery; rc != nil && (rc.MisplacedObjects != nil || rc.DegradedObjects != nil) {
				pl.warnings = append(pl.warnings, fmt.Sprintf("Movement that waits may start: %d misplaced and %d degraded objects now.", deref(rc.MisplacedObjects), deref(rc.DegradedObjects)))
			}
		default:
			pl.warnings = append(pl.warnings, "Scrubs that are due start again, and use disk bandwidth.")
		}
	}
	if err != nil {
		return nil, err
	}
	for _, other := range snap.Flags {
		// Only the flags of an operator: sortbitwise, recovery_deletes and the like are set for good by an upgrade.
		if other != f && operatorFlags[other] {
			pl.warnings = append(pl.warnings, "Also set: "+other+" ("+flagSince(snap, other)+").")
		}
	}
	pl.warnings = append(pl.warnings, deploymentNote(s, snap, pinFlags))
	pl.writes = []cephgate.Write{cmd}
	pl.facts = factsOfSnapshot(snap, pinFlags, nil)
	return pl, nil
}

func deref(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

func analysisIDs(ids []int32) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = "osd." + strconv.Itoa(int(id))
	}
	if len(parts) > 8 {
		return strings.Join(parts[:8], ", ") + fmt.Sprintf(" and %d more", len(parts)-8)
	}
	return strings.Join(parts, ", ")
}

func (s *session) planOSDs(ctx context.Context, snap *cluster.Snapshot, req changeRequest) (*plan, error) {
	out := req.out()
	pl := &plan{req: req, kind: pinOSDs}
	_, check, err := s.placementCheck(ctx)
	if err != nil {
		check = nil
	}
	pl.snap, pl.check = snap, check
	c, err := analysis.PreviewOSDs(ctx, snap, check, req.osds, out)
	switch {
	case errors.Is(err, analysis.ErrNoMaps):
		pl.blockers = append(pl.blockers, "The OSD map and the CRUSH map are not loaded: the effect cannot be computed.")
		pl.facts = factsOfSnapshot(snap, pinOSDs, nil)
		return pl, nil
	case err != nil:
		return nil, err
	}
	pl.detail = c
	state := "true"
	if out {
		state = "false"
	}
	for _, id := range req.osds {
		pl.changes = append(pl.changes, sdkaction.Change{Path: "/osds/osd." + strconv.Itoa(int(id)) + "/in", Op: sdkaction.ChangeReplace, Before: quoted(out), After: state})
	}
	pl.blockers = append(pl.blockers, c.Blockers...)
	moved := fmt.Sprintf("%d placement groups move", c.PGsMove)
	if c.BytesMove != nil {
		moved = fmt.Sprintf("About %s moves in %d placement groups", analysis.HumanBytes(*c.BytesMove), c.PGsMove)
		if h := c.BytesMoveHigh; h != nil && *h > *c.BytesMove {
			moved = fmt.Sprintf("About %s, at most %s, moves in %d placement groups", analysis.HumanBytes(*c.BytesMove), analysis.HumanBytes(*h), c.PGsMove)
		}
		if c.SizesApproximate {
			moved += " (about: the mean group of each pool; at most: the real use of the OSDs the data leaves, which decides the fill)"
		}
	}
	if out {
		pl.warnings = append(pl.warnings, moved+" to other OSDs.")
	} else {
		// Nothing moves to an OSD that is down until it starts.
		var up, down []int32
		for _, id := range req.osds {
			if slices.ContainsFunc(snap.OSDs, func(o cluster.OSD) bool { return o.ID == id && o.Exists && !o.Up }) {
				down = append(down, id)
			} else {
				up = append(up, id)
			}
		}
		switch {
		case len(up) == 0:
			pl.warnings = append(pl.warnings, "Nothing moves to "+analysisIDs(down)+" now: it is down, and data moves to it once it starts.")
			if c.PGsMove > 0 {
				pl.warnings = append(pl.warnings, moved+" among the other OSDs now.")
			}
		default:
			pl.warnings = append(pl.warnings, moved+" back to "+analysisIDs(up)+".")
			if len(down) > 0 {
				pl.warnings = append(pl.warnings, analysisIDs(down)+" is down: data moves to it once it starts.")
			}
		}
		pl.warnings = append(pl.warnings, inNotes(snap, req.osds)...)
	}
	for _, f := range moveFlags {
		if slices.Contains(snap.Flags, f.flag) {
			pl.warnings = append(pl.warnings, f.flag+" is set: "+f.holds+" until it is cleared.")
		}
	}
	if rc := snap.Recovery; rc != nil && (deref(rc.MisplacedObjects) > 0 || deref(rc.DegradedObjects) > 0) {
		pl.warnings = append(pl.warnings, fmt.Sprintf("Data moves already: %d misplaced and %d degraded objects now; this adds to it.", deref(rc.MisplacedObjects), deref(rc.DegradedObjects)))
	}
	pl.warnings = append(pl.warnings, c.Warnings...)
	if len(c.Fills) > 0 {
		f := c.Fills[0]
		pl.warnings = append(pl.warnings, fmt.Sprintf("Fullest afterwards: osd.%d at %.0f %% (now %.0f %%).", f.OSD, f.After, f.Before))
	}
	if out {
		pl.warnings = append(pl.warnings, stickNote(snap, req.osds, c.Down))
	}
	pl.warnings = append(pl.warnings, deploymentNote(s, snap, pinOSDs))
	var cmd cephgate.Write
	if out {
		cmd, err = cephgate.Out(req.osds)
	} else {
		cmd, err = cephgate.In(req.osds)
	}
	if err != nil {
		return nil, err
	}
	pl.writes = []cephgate.Write{cmd}
	pl.facts = factsOfSnapshot(snap, pinOSDs, nil)
	return pl, nil
}

// inNotes says, for an in, which OSDs sit on a device that Ceph's health module predicts to fail.
func inNotes(snap *cluster.Snapshot, ids []int32) []string {
	var out []string
	for _, d := range snap.Devices {
		if d.LifeExpectancyMin == "" && d.LifeExpectancyMax == "" {
			continue
		}
		for _, id := range ids {
			if slices.Contains(d.Daemons, "osd."+strconv.Itoa(int(id))) {
				out = append(out, fmt.Sprintf("Ceph predicts the device %s of osd.%d to fail (life expectancy %s to %s): the in puts data on it again.",
					d.ID, id, cmp.Or(d.LifeExpectancyMin, "unknown"), cmp.Or(d.LifeExpectancyMax, "unknown")))
			}
		}
	}
	return out
}

// stickNote says whether the out holds: Ceph marks an OSD that was marked out by hand in again only when its daemon
// boots and mon_osd_auto_mark_in is true.
func stickNote(snap *cluster.Snapshot, ids, down []int32) string {
	auto := "false (its default)"
	for _, c := range snap.Config {
		if c.Name == "mon_osd_auto_mark_in" && (c.Section == "mon" || c.Section == "global") {
			if c.ValueHidden {
				auto = "not shown (sensitive: false)"
			} else {
				auto = c.Value
			}
		}
	}
	text := "Ceph keeps " + analysisIDs(ids) + " out until somebody marks it in; mon_osd_auto_mark_in, which would mark it in when its daemon starts, is " + auto + "."
	if len(down) > 0 {
		text += " " + analysisIDs(down) + " is down: its data is rebuilt from the other copies."
	}
	return text
}

func (s *session) planUpmaps(ctx context.Context, snap *cluster.Snapshot, req changeRequest) (*plan, error) {
	pl := &plan{req: req, kind: pinUpmaps}
	ps := snap.Placement()
	if ps == nil {
		pl.blockers = append(pl.blockers, "The OSD map is not loaded: the upmap entries are not known.")
		pl.facts = factsOfSnapshot(snap, pinFlags, nil)
		return pl, nil
	}
	if st := snap.Part(cluster.PartOSDMap); st.State != cluster.StateOK {
		pl.blockers = append(pl.blockers, "The OSD map is not current ("+string(st.State)+").")
	}
	all, err := ps.LeftoverUpmaps(ctx)
	if err != nil {
		return nil, err
	}
	release := s.release(snap)
	kept := 0
	for _, l := range all {
		var cmd cephgate.Write
		var cerr error
		switch {
		case l.Effect != placement.EffectNone || l.AssumedReweight:
			kept++
			pl.warnings = append(pl.warnings, fmt.Sprintf("Kept: %s of %s names %s and may change where the group is.", l.Table, l.PG, analysisIDs(l.OSDs)))
			continue
		case len(pl.entries) == maxUpmapRemovals:
			kept++
			continue
		case l.Table == "pg_upmap":
			cmd, cerr = cephgate.RmUpmap(cephgate.TableUpmap, l.PG.Pool, l.PG.PS)
		case l.Table == "pg_upmap_items":
			cmd, cerr = cephgate.RmUpmap(cephgate.TableItems, l.PG.Pool, l.PG.PS)
		case l.Table == "pg_upmap_primaries":
			spec, _ := cephcmd.LookupChange(cephcmd.CmdRmPGUpmapPrimary)
			if release == 0 || release < spec.MinRelease {
				kept++
				pl.warnings = append(pl.warnings, fmt.Sprintf("Kept: pg_upmap_primaries of %s; this release of Ceph is not known to remove it.", l.PG))
				continue
			}
			cmd, cerr = cephgate.RmUpmap(cephgate.TablePrimaries, l.PG.Pool, l.PG.PS)
		default:
			kept++
			continue
		}
		if cerr != nil {
			return nil, cerr
		}
		pl.entries = append(pl.entries, upmapRef{table: l.Table, pg: l.PG})
		pl.writes = append(pl.writes, cmd)
		pl.changes = append(pl.changes, sdkaction.Change{Path: "/" + l.Table + "/" + l.PG.String(), Op: sdkaction.ChangeRemove, Before: quoted(l.OSDs)})
	}
	if len(pl.entries) == 0 {
		pl.blockers = append(pl.blockers, "No upmap entry names an OSD that does not exist and is proven to have no effect.")
	} else {
		pl.warnings = append([]string{fmt.Sprintf("Removes %d upmap entries that name OSDs that do not exist; none changes where data is.", len(pl.entries))}, pl.warnings...)
	}
	if kept > 0 {
		pl.warnings = append(pl.warnings, fmt.Sprintf("%d entries are kept.", kept))
	}
	pl.warnings = append(pl.warnings, "This cannot be undone: Ceph does not take entries for OSDs that do not exist.", deploymentNote(s, snap, pinUpmaps))
	pl.facts = factsOfSnapshot(snap, pinUpmaps, pl.entries)
	return pl, nil
}

// maxReviewed bounds the dry runs a connection remembers.
const maxReviewed = 64

// reviewedFacts are the facts of the last dry runs of a connection by their revision.
type reviewedFacts struct {
	mu    sync.Mutex
	byRev map[string]facts
	order []string
}

func (r *reviewedFacts) put(revision string, f facts) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byRev == nil {
		r.byRev = map[string]facts{}
	}
	if _, ok := r.byRev[revision]; ok {
		return
	}
	r.byRev[revision] = f
	r.order = append(r.order, revision)
	if len(r.order) > maxReviewed {
		delete(r.byRev, r.order[0])
		r.order = r.order[1:]
	}
}

func (r *reviewedFacts) get(revision string) (facts, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f, ok := r.byRev[revision]
	return f, ok
}

// freshWait bounds the wait of a dry run for the snapshot that shows this connection's own last write.
var freshWait = 30 * time.Second

// fresh is the newest snapshot, once it shows this connection's last write: right after a change the refresh lags,
// and a dry run of the snapshot before would be refused as a conflict. After freshWait it is the newest there is.
func (s *session) fresh(ctx context.Context) (*cluster.Snapshot, error) {
	snap, err := s.newest()
	if err != nil {
		return nil, err
	}
	want := s.wrote.Load()
	if snap.Epoch < want {
		wctx, cancel := context.WithTimeout(ctx, freshWait)
		defer cancel()
		_, v := s.current()
		for snap.Epoch < want {
			if _, v, err = s.next(wctx, v); err != nil {
				break
			}
			if snap, err = s.newest(); err != nil {
				return nil, err
			}
		}
		if ctx.Err() != nil {
			return snap, ctx.Err()
		}
	}
	// The status announces a newer OSD map or placement groups than the snapshot holds (somebody changed a flag or a
	// pool a moment ago): wait a short while for their read, so that the dry run and the run judge equally fresh data.
	// What is still not current then is refused as before.
	if announced(snap) {
		wctx, cancel := context.WithTimeout(ctx, announcedWait)
		defer cancel()
		// Ask for the read now: a part that was read a moment ago is otherwise held back for some seconds.
		_, _ = s.cluster.ReadAnnounced(wctx, changeParts...)
		if snap, err = s.newest(); err != nil {
			return nil, err
		}
		_, v := s.current()
		for announced(snap) {
			if _, v, err = s.next(wctx, v); err != nil {
				break
			}
			if snap, err = s.newest(); err != nil {
				return nil, err
			}
		}
	}
	return snap, ctx.Err()
}

// announcedWait is how long a change waits for the parts that the status announces newer.
const announcedWait = 10 * time.Second

// changeParts are the parts that the dry run of a change judges.
var changeParts = []cluster.Part{cluster.PartOSDMap, cluster.PartPGs, cluster.PartUsage, cluster.PartPoolUsage}

// announced says that a part a change judges is not current only because the status reports a newer version of it.
func announced(snap *cluster.Snapshot) bool {
	for _, p := range changeParts {
		if st := snap.Part(p); st.State == cluster.StateStale && st.Cause == cluster.CauseChanged {
			return true
		}
	}
	return false
}

// planChange computes the dry run of a change on the newest snapshot.
func (s *session) planChange(ctx context.Context, req changeRequest) (*plan, *cluster.Snapshot, error) {
	snap, err := s.fresh(ctx)
	if err != nil {
		return nil, nil, err
	}
	var pl *plan
	switch req.action {
	case actionSetFlag, actionUnsetFlag:
		pl, err = s.planFlag(ctx, snap, req)
	case actionOutOSDs, actionInOSDs:
		pl, err = s.planOSDs(ctx, snap, req)
	case actionRemoveLeftover:
		pl, err = s.planUpmaps(ctx, snap, req)
	default:
		err = &resource.ResourceOperationError{Code: "UNSUPPORTED", Title: "Unknown action", Message: "The action " + req.action + " is not a change of this plugin."}
	}
	if err != nil {
		return nil, nil, err
	}
	if snap.Conn.State != cluster.ConnOK {
		pl.blockers = append([]string{"The connection to the cluster is " + string(snap.Conn.State) + "."}, pl.blockers...)
	}
	pl.facts.Request = req.requestKey()
	pl.revision = pl.facts.revision()
	s.reviewed.put(pl.revision, pl.facts)
	return pl, snap, nil
}

// previewPlan is the dry run that a person sees: planChange, and what the change gate would refuse on the cluster as
// it is now, in the gate's own words. The gate judges the run again right before the write; the dry run shows its
// refusal first, so that a change is not offered and then refused for a limit the dry run did not tell.
func (s *session) previewPlan(ctx context.Context, req changeRequest) (*plan, error) {
	pl, snap, err := s.planChange(ctx, req)
	if err != nil {
		return nil, err
	}
	if want := s.wrote.Load(); snap.Epoch < want {
		// The wait of fresh ran out: say so, or the dry run ends with no revision and the person is told only that the run
		// has no dry run. A run goes on as it did: its revision is compared with a read of the cluster.
		pl.blockers = append(pl.blockers, fmt.Sprintf("After %s the newest read of the cluster does not show your last change yet (its OSD map is of epoch %d, the change made %d), so a dry run would be of the cluster before it.", freshWait, snap.Epoch, want))
	}
	if len(pl.writes) > 0 {
		release := s.release(snap)
		if err := cephgate.Check(ctx, s.runner, release, pl.writes...); err != nil {
			var no *cephgate.Refusal
			if !errors.As(err, &no) {
				return nil, err
			}
			pl.blockers = append(pl.blockers, no.Reason)
		}
	}
	return pl, nil
}

// clusterTarget checks that an instance change names the cluster of the session or one of its OSDs.
func clusterTarget(s *session, req resource.ActionRequest) error {
	snap, err := s.newest()
	if err != nil {
		return err
	}
	switch req.Reference.Address.Type {
	case typeCluster:
		if req.Reference.Address.ID != snap.FSID {
			return &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This connection reaches the cluster " + snap.FSID + ", not " + req.Reference.Address.ID + "."}
		}
		if inc := req.Reference.Incarnation; inc != nil && *inc != snap.FSID {
			return &resource.ResourceOperationError{Code: "CONFLICT", Title: "Another cluster", Message: "The record is of another cluster."}
		}
	case typeOSD:
		// The record's incarnation is the OSD's uuid: an OSD made again under the same id is another one.
		if inc := req.Reference.Incarnation; inc != nil {
			id, _ := osdOfName(req.Reference.Address.ID)
			i := slices.IndexFunc(snap.OSDs, func(o cluster.OSD) bool { return o.ID == id && o.Exists })
			if i < 0 || snap.OSDs[i].UUID != *inc {
				return &resource.ResourceOperationError{Code: "CONFLICT", Title: "Another OSD", Message: "The record is of an OSD that no longer exists under this id: it was removed or made again."}
			}
		}
	default:
		return &resource.ResourceOperationError{Code: "UNSUPPORTED", Title: "Not a change of this type", Message: "Changes run on the cluster and on OSDs."}
	}
	return nil
}

func (p *provider) previewChange(ctx context.Context, s *session, req resource.ActionRequest) (sdkaction.Preview, error) {
	if err := p.optIn(ctx, s); err != nil {
		return sdkaction.Preview{}, err
	}
	if err := clusterTarget(s, req); err != nil {
		return sdkaction.Preview{}, err
	}
	c, err := readChange(req)
	if err != nil {
		return sdkaction.Preview{}, err
	}
	pl, err := s.previewPlan(ctx, c)
	if err != nil {
		return sdkaction.Preview{}, err
	}
	return pl.preview(), nil
}

// planOf is the answer of the plan read.
func planOf(pl *plan) planOutput {
	out := planOutput{Action: pl.req.action, Revision: pl.revision, Warnings: nonNil(pl.warnings), Blockers: nonNil(pl.blockers), Changes: []string{}, Detail: pl.detail}
	if len(pl.blockers) > 0 {
		out.Revision = ""
	}
	for _, w := range pl.writes {
		out.Changes = append(out.Changes, w.Words())
	}
	return out
}

func (p *provider) planChangeAction(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
	if err := p.optIn(ctx, s); err != nil {
		return resource.Value{}, err
	}
	params, err := parameters(req.Input, "action", "flag", "osds")
	if err != nil {
		return resource.Value{}, err
	}
	action, err := textParam(params, "action", true, 64)
	if err != nil {
		return resource.Value{}, err
	}
	input := map[string]any{}
	for _, k := range []string{"flag", "osds"} {
		if v, ok := params[k]; ok {
			input[k] = v
		}
	}
	value, err := resource.ValueFromNative(input)
	if err != nil {
		return resource.Value{}, invalidInput("", "The parameters cannot be read.")
	}
	c, err := readChange(resource.ActionRequest{Action: action, Input: value})
	if err != nil {
		return resource.Value{}, err
	}
	pl, err := s.previewPlan(ctx, c)
	if err != nil {
		return resource.Value{}, err
	}
	return answer(planOf(pl))
}

// ---- runs ------------------------------------------------------------------

// changeOutcome is the answer of a change that was made.
type changeOutcome struct {
	Outcome string `json:"outcome"` // done
	Message string `json:"message"`
	// Said is what Ceph printed.
	Said []string `json:"said"`
	// Undo is the action that ends the state this change left, with its input; absent where none exists.
	Undo *undoRef `json:"undo,omitempty"`
	// Window is what changed in the cluster between the read before the write and the read after it, besides the
	// change itself.
	Window []string `json:"window"`
	// Meanwhile are the blockers of this change together with what somebody else changed in the window: what the dry
	// run would have refused. Another computer's plugin is not serialised with this one.
	Meanwhile []string `json:"meanwhile"`
}

type undoRef struct {
	Action string         `json:"action"`
	Input  map[string]any `json:"input"`
	Text   string         `json:"text"`
}

func refused(code, title, message string) error {
	return resource.WriteRefused(&resource.ResourceOperationError{Code: code, Title: title, Message: message})
}

// notKnown is the answer of a change whose outcome is not known. Its class is not one that says the request was
// answered, so the host does not take it for proof that nothing was written.
func notKnown(message string) error {
	return &resource.ResourceOperationError{Code: "UNAVAILABLE", Title: "Outcome not known", Message: message}
}

func (p *provider) runChange(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
	if err := p.optIn(ctx, s); err != nil {
		return resource.Value{}, err
	}
	if err := clusterTarget(s, req); err != nil {
		return resource.Value{}, resource.WriteRefused(err)
	}
	c, err := readChange(req)
	if err != nil {
		return resource.Value{}, resource.WriteRefused(err)
	}
	want := c.revision
	if req.ExpectedRevision != nil {
		want = *req.ExpectedRevision
	}
	if want == "" {
		return resource.Value{}, refused("INVALID_REQUEST", "No dry run", "A change runs only against the revision of its dry run, and this request names none. Nothing was changed.")
	}
	// One change at a time on a connection: a second press while one runs changes nothing.
	if !s.changing.TryLock() {
		return resource.Value{}, refused("CONFLICT", "Another change runs", "Another change runs on this connection. Nothing was changed; look at the cluster when it ended and try again.")
	}
	defer s.changing.Unlock()
	ctx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()

	pl, snap, err := s.planChange(ctx, c)
	if err != nil {
		return resource.Value{}, resource.WriteRefused(err)
	}
	if len(pl.blockers) > 0 {
		return resource.Value{}, refused("CONFLICT", "Refused", "Not changed: "+strings.Join(pl.blockers, " "))
	}
	release := s.release(snap)
	// The facts again, from the cluster itself and not from the snapshot, right before the write.
	before, raw, err := cephcmd.Run(ctx, s.runner, release, cephcmd.OSDDump())
	if err != nil {
		return resource.Value{}, refused("UNAVAILABLE", "Cluster not read", "The OSD map could not be read right before the change, so it was not made: "+commandWords(err)+".")
	}
	now, err := factsOfDump(before, raw, pl.kind, pl.entries)
	if err != nil {
		return resource.Value{}, refused("UNAVAILABLE", "Cluster not read", "The OSD map could not be read right before the change, so it was not made.")
	}
	now.Request = pl.facts.Request
	if now.revision() != want {
		why := differences(pl.facts, now)
		if was, ok := s.reviewed.get(want); ok && pl.revision != want {
			// The dry run the person saw, against the cluster read now.
			why = differences(was, now)
			if was.Request != now.Request {
				why = append([]string{"the dry run was of another change (" + was.Request + ")"}, why...)
			}
		} else if pl.revision != want {
			// The revision is not that of this change on the cluster of the newest read: the dry run was of another
			// change, or of the cluster as it was before.
			why = append([]string{"the dry run was of another change, or the cluster is no longer as the dry run saw it"}, why...)
		}
		if len(why) == 0 {
			why = []string{"the cluster is no longer as the dry run saw it"}
		}
		return resource.Value{}, refused("CONFLICT", "The cluster changed", "Not changed: "+strings.Join(why, "; ")+". Look at the dry run again.")
	}
	target, ok := s.runner.(cephgate.Target)
	if !ok {
		return resource.Value{}, refused("FORBIDDEN", "Changes are off", "The transport of this connection takes no change. Nothing was changed.")
	}
	var said []string
	var failure error
	done := 0
	// What a read of the cluster has in flight or has read until the write is done describes the cluster before it: the
	// refresh does not use it (see cluster.Invalidate).
	s.cluster.Invalidate()
	for _, w := range pl.writes {
		// The opt-in is read again before each command, also between the OSDs of one change.
		out, err := cephgate.Send(ctx, target, release, w, func(ctx context.Context) error {
			if why := p.optedOut(ctx, s); why != "" {
				return errors.New(why)
			}
			return nil
		})
		var no *cephgate.Refusal
		var stopped *cephgate.Stopped
		if errors.As(err, &stopped) {
			// An out or an in went one OSD at a time and stopped after its first: the read after tells what is out.
			said = appendSaid(said, out)
			failure = err
			break
		}
		if done == 0 && errors.As(err, &no) {
			// The gate sent nothing: the cluster is as before.
			return resource.Value{}, refused("CONFLICT", "Refused by the change limits", no.Error())
		}
		if done == 0 && errors.Is(err, cephgate.ErrTicketOld) {
			// The runner connected too late to write on what the gate had read.
			return resource.Value{}, refused("UNAVAILABLE", "Not sent", "Connecting to the cluster took too long after the change limits were checked, so what they judged was too old to write on. Nothing was changed; try again.")
		}
		if done == 0 && errors.Is(err, cephcmd.ErrNotAllowed) {
			// The runner refused the approval before anything left this computer.
			return resource.Value{}, refused("FORBIDDEN", "Not sent", "The runner of this connection refused the change before it left this computer. Nothing was changed.")
		}
		said = appendSaid(said, out)
		if err != nil {
			failure = err
			break
		}
		done++
	}
	// Reads that ran while the write did describe the cluster before it too.
	s.cluster.Invalidate()
	// The outcome is read from the cluster, also when the caller went away.
	actx, acancel := context.WithTimeout(context.WithoutCancel(ctx), afterTimeout)
	defer acancel()
	after, rawAfter, aerr := cephcmd.Run(actx, s.runner, release, cephcmd.OSDDump())
	if aerr == nil {
		s.wrote.Store(after.Epoch)
	}
	return judgeOutcome(actx, pl, now, failure, done, said, after, rawAfter, aerr)
}

// stoppedWords says how an out or an in of several OSDs that was sent one OSD at a time stopped: what went, what was
// sent without an answer (and what the read afterwards shows of it, when after is not nil), and what was not sent.
func stoppedWords(st *cephgate.Stopped, after *cephcmd.OSDDumpReport, out bool) string {
	var parts []string
	if len(st.Sent) > 0 {
		parts = append(parts, analysisIDs(st.Sent)+" went")
	}
	for _, id := range st.Unknown {
		text := "osd." + strconv.Itoa(int(id)) + " was sent, but its answer was lost: "
		i := -1
		if after != nil {
			i = slices.IndexFunc(after.OSDs, func(o cephcmd.OSDState) bool { return o.ID == id })
		}
		if i >= 0 {
			text += "the read afterwards shows it " + map[bool]string{true: "in", false: "out"}[after.OSDs[i].In]
		} else {
			text += "it may be " + map[bool]string{true: "out", false: "in"}[out]
		}
		parts = append(parts, text)
	}
	text := strings.Join(parts, "; ")
	if len(st.Sent)+len(st.Unknown)+len(st.Rest) > 1 {
		text = "It was sent one OSD at a time: " + text
	}
	if len(st.Rest) == 0 {
		return text + "."
	}
	why := commandWords(st.Err)
	if len(st.Unknown) > 0 {
		why = "the answer of " + analysisIDs(st.Unknown) + " was lost (" + why + ")"
	}
	return text + ", and " + analysisIDs(st.Rest) + " not, because " + why + "."
}

// appendSaid adds what Ceph said on its error stream to said.
func appendSaid(said []string, out cephcmd.Output) []string {
	if w := strings.TrimSpace(string(out.Stderr)); w != "" {
		said = append(said, previewText(w))
	}
	return said
}

// flagsBreach says that the flags read after a change are over the limits of the gate, which they are, what this
// change did to a flag, and the way out: the flags to clear, in order, that end it and that the gate lets clear (the
// change's own flag first when that is enough). "" when they are within the limits.
func flagsBreach(pl *plan, after *cephcmd.OSDDumpReport) string {
	err := cephgate.JudgeFlags(after.Flags)
	if err == nil {
		return ""
	}
	text := "The flags are now over the change limits: " + err.Error() + "."
	switch pl.req.action {
	case actionSetFlag:
		text += " This change set " + string(pl.req.flag) + "."
	case actionUnsetFlag:
		text += " This change cleared " + string(pl.req.flag) + "."
	}
	if way := breachWay(pl, after); len(way) > 0 {
		var names, cmds []string
		for _, f := range way {
			w, _ := cephgate.UnsetFlag(f)
			names, cmds = append(names, string(f)), append(cmds, w.Words())
		}
		text += " Clear " + strings.Join(names, ", then ") + " (" + strings.Join(cmds, "; ") + ")."
	}
	return text + " Until then the plugin refuses every set and out."
}

// breachWay is the way out of a breach of the flag limits that flagsBreach names: the flags to clear, in order.
func breachWay(pl *plan, after *cephcmd.OSDDumpReport) []cephcmd.Flag {
	downIn := 0
	for _, o := range after.OSDs {
		if !o.Up && o.In && slices.Contains(o.State, "exists") && !slices.Contains(o.State, "destroyed") {
			downIn++
		}
	}
	return cephgate.WayOut(after.Flags, downIn, pl.req.flag)
}

// togetherWith are the blockers of an out together with the OSDs that somebody else marked out between the read
// before the write and the read after it, judged on the snapshot of the dry run. None for other changes.
func togetherWith(ctx context.Context, pl *plan, after *cephcmd.OSDDumpReport) []string {
	if pl.req.action != actionOutOSDs || pl.snap == nil {
		return nil
	}
	ids := slices.Clone(pl.req.osds)
	for _, o := range after.OSDs {
		if !o.In && !slices.Contains(ids, o.ID) && slices.ContainsFunc(pl.snap.OSDs, func(x cluster.OSD) bool { return x.ID == o.ID && x.In }) {
			ids = append(ids, o.ID)
		}
	}
	if len(ids) == len(pl.req.osds) {
		return nil
	}
	c, err := analysis.PreviewOSDs(ctx, pl.snap, pl.check, ids, true)
	if err != nil {
		return []string{"Whether the cluster keeps its data with " + analysisIDs(ids) + " out is not known: " + err.Error() + "."}
	}
	return c.Blockers
}

// commandWords is the public form of a failed command.
func commandWords(err error) string {
	var no *cephgate.Refusal
	if errors.As(err, &no) {
		return "the change gate refused it (" + no.Reason + ")"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "no answer came within the time limit"
	}
	var ce *cephcmd.Error
	if errors.As(err, &ce) {
		switch ce.Kind {
		case cephcmd.KindTransport:
			return "the connection to the cluster was lost"
		case cephcmd.KindUnavailable:
			return "the monitors did not answer in time"
		case cephcmd.KindCanceled:
			return "the request was cancelled"
		}
		if ce.Detail != "" {
			return "Ceph said: " + previewText(ce.Detail)
		}
	}
	return "the command failed"
}

// cephRefused says that Ceph answered the write with an error of its own: it ran and refused.
func cephRefused(err error) bool {
	var ce *cephcmd.Error
	if !errors.As(err, &ce) {
		return false
	}
	switch ce.Kind {
	case cephcmd.KindTransport, cephcmd.KindUnavailable, cephcmd.KindCanceled, cephcmd.KindTooLarge:
		return false
	}
	return ce.ExitCode != 0
}

// judgeOutcome reads the outcome of a change from the read after it.
func judgeOutcome(ctx context.Context, pl *plan, before facts, failure error, done int, said []string, after *cephcmd.OSDDumpReport, raw []byte, aerr error) (resource.Value, error) {
	v, err := outcomeOf(ctx, pl, before, failure, done, said, after, raw, aerr)
	var e *resource.ResourceOperationError
	if err == nil || !errors.As(err, &e) {
		return v, err
	}
	// The flags afterwards, whatever the outcome; a done change tells a breach in its own answer.
	switch {
	case aerr != nil && (pl.req.action == actionSetFlag || pl.req.action == actionUnsetFlag):
		e.Message += " The flags could not be checked afterwards."
	case aerr == nil:
		if breach := flagsBreach(pl, after); breach != "" {
			e.Message = breach + " " + e.Message
		}
	}
	return v, err
}

// outcomeOf is the outcome of a change as the read after it shows it; judgeOutcome adds the state of the flags.
func outcomeOf(ctx context.Context, pl *plan, before facts, failure error, done int, said []string, after *cephcmd.OSDDumpReport, raw []byte, aerr error) (resource.Value, error) {
	if aerr != nil {
		what := "The change was sent"
		var stopped *cephgate.Stopped
		switch {
		case errors.As(failure, &stopped):
			what = strings.TrimSuffix(stoppedWords(stopped, nil, pl.req.out()), ".")
		case failure != nil:
			what = "The change failed (" + commandWords(failure) + ")"
		}
		if len(said) > 0 {
			what += ". Ceph said: " + strings.Join(said, "; ")
		}
		return resource.Value{}, notKnown(what + ", and the OSD map could not be read afterwards (" + commandWords(aerr) + "): whether it was made is not known. Look at the cluster before you try again.")
	}
	state, err := factsOfDump(after, raw, pl.kind, pl.entries)
	if err != nil {
		return resource.Value{}, notKnown("The change was sent, and the OSD map read afterwards could not be understood: whether it was made is not known.")
	}
	state.Request = before.Request
	var stopped *cephgate.Stopped
	items, all, none := stateOf(pl, after, raw)
	window := differences(before, state)
	window = slices.DeleteFunc(window, func(w string) bool { return mentionsTarget(pl, w) })
	switch {
	case all:
		out := changeOutcome{Outcome: "done", Message: doneMessage(pl, after.Flags), Said: nonNil(said), Undo: undoOf(pl), Window: nonNil(window), Meanwhile: []string{}}
		if breach := flagsBreach(pl, after); breach != "" {
			// Several processes set flags at the same moment: each was within the limits, together they are not. This is
			// told first; nothing is cleared on its own. The way back is the clearing the message names, when it is one
			// command; otherwise the text alone leads, and no undo would leave the limits broken.
			out.Message = breach + " " + out.Message
			out.Meanwhile = append(out.Meanwhile, breach)
			out.Undo = nil
			if way := breachWay(pl, after); len(way) == 1 {
				w, _ := cephgate.UnsetFlag(way[0])
				out.Undo = &undoRef{Action: actionUnsetFlag, Input: map[string]any{"flag": string(way[0])}, Text: w.Words()}
			}
		}
		if len(window) > 0 {
			// Two computers are not serialised: what somebody else did meanwhile is judged with this change.
			out.Meanwhile = append(out.Meanwhile, togetherWith(ctx, pl, after)...)
			out.Message += " The cluster changed meanwhile, besides this change: " + strings.Join(window, "; ") + "."
			if len(out.Meanwhile) > 0 {
				out.Message += " Together the dry run would have refused it: " + strings.Join(out.Meanwhile, " ")
			} else {
				out.Message += " The plugin did not judge that change."
			}
			if out.Undo != nil {
				out.Message += " The way back: " + out.Undo.Text + "."
			}
		}
		return answer(out)
	case none && failure != nil && cephRefused(failure) && done == 0 && state.revision() == before.revision():
		// Ceph refused it, and the read after proves that nothing changed.
		hint := ""
		if ce := (*cephcmd.Error)(nil); errors.As(failure, &ce) && ce.Kind == cephcmd.KindDenied {
			hint = " Check the capabilities of the change user (README)."
		}
		return resource.Value{}, refused("PERMISSION_DENIED", "Ceph refused the change",
			"Not changed: Ceph refused it ("+commandWords(failure)+"), and a read afterwards shows the cluster as before."+hint)
	case none && failure == nil:
		return resource.Value{}, notKnown("Ceph accepted the change, but the OSD map read afterwards does not show it: " + strings.Join(items, "; ") + ". Look at the cluster before you try again.")
	case none && cephRefused(failure):
		return resource.Value{}, notKnown("Ceph refused the change (" + commandWords(failure) + ") and the read afterwards does not show it, but the cluster changed meanwhile, so it is not proven that nothing was made: " +
			strings.Join(window, "; ") + ".")
	case none && errors.As(failure, &stopped) && len(stopped.Unknown) > 0:
		// Only the command whose answer was lost can still arrive; the rest was never sent.
		return resource.Value{}, notKnown(stoppedWords(stopped, after, pl.req.out()) + " The command of " + analysisIDs(stopped.Unknown) +
			" can still arrive, so whether it will be made is not known. Look at the cluster before you try again.")
	case none:
		return resource.Value{}, notKnown("The change was sent and " + commandWords(failure) + " before Ceph answered. The read afterwards does not show it: " + strings.Join(items, "; ") +
			". A command that was sent can still arrive, so it is not known whether it will be made. Look at the cluster before you try again.")
	}
	what := "Only part of the change shows: " + strings.Join(items, "; ") + "."
	switch {
	case errors.As(failure, &stopped):
		what += " " + stoppedWords(stopped, after, pl.req.out())
	case failure != nil:
		what += " The rest failed: " + commandWords(failure) + "."
	}
	return resource.Value{}, &resource.ResourceOperationError{Code: "PARTIAL_RESULT", Title: "Part of the change was made", Message: what}
}

// stateOf says, for each part of a change, whether the read after shows it made, and whether all or none of it is.
func stateOf(pl *plan, after *cephcmd.OSDDumpReport, raw []byte) (items []string, all, none bool) {
	all, none = true, true
	mark := func(made bool, text string) {
		if made {
			none = false
		} else {
			all = false
		}
		items = append(items, text)
	}
	switch pl.req.action {
	case actionSetFlag, actionUnsetFlag:
		set := slices.Contains(after.Flags, string(pl.req.flag))
		made := set == (pl.req.action == actionSetFlag)
		mark(made, fmt.Sprintf("%s is %s", pl.req.flag, map[bool]string{true: "set", false: "not set"}[set]))
	case actionOutOSDs, actionInOSDs:
		for _, id := range pl.req.osds {
			i := slices.IndexFunc(after.OSDs, func(o cephcmd.OSDState) bool { return o.ID == id })
			in := i >= 0 && after.OSDs[i].In
			made := i >= 0 && in == !pl.req.out()
			mark(made, fmt.Sprintf("osd.%d is %s", id, map[bool]string{true: "in", false: "out"}[in]))
		}
	case actionRemoveLeftover:
		var u dumpUpmaps
		_ = json.Unmarshal(raw, &u)
		for _, e := range pl.entries {
			_, present := u.entry(e.table, e.pg.String())
			mark(!present, fmt.Sprintf("%s of %s is %s", e.table, e.pg, map[bool]string{true: "still there", false: "removed"}[present]))
		}
	}
	return items, all, none
}

// flagsDiff is the difference of the flags in the window.
var flagsDiff = regexp.MustCompile(`^the flags were \[(.*)\], now \[(.*)\]$`)

// mentionsTarget says that a difference of the window is the change itself.
func mentionsTarget(pl *plan, w string) bool {
	switch pl.req.action {
	case actionSetFlag, actionUnsetFlag:
		// The flags of the change only: a flag that somebody else set or cleared meanwhile stays in the window.
		m := flagsDiff.FindStringSubmatch(w)
		if m == nil {
			return false
		}
		others := func(list string) []string {
			return slices.DeleteFunc(strings.Split(list, ","), func(f string) bool { return f == string(pl.req.flag) || f == "" })
		}
		return slices.Equal(others(m[1]), others(m[2]))
	case actionOutOSDs, actionInOSDs:
		for _, id := range pl.req.osds {
			if strings.Contains(w, fmt.Sprintf("osd.%d ", id)) {
				return true
			}
		}
	case actionRemoveLeftover:
		return strings.HasPrefix(w, "was pg_")
	}
	return false
}

// moveFlags are the flags that hold back data an out or an in moves, with what each holds back.
var moveFlags = []struct{ flag, holds string }{
	{string(cephcmd.FlagNoRecover), "norecover holds back recovery and backfill"},
	{string(cephcmd.FlagNoBackfill), "nobackfill holds back backfill"},
	{string(cephcmd.FlagNoRebalance), "norebalance holds back data that is only misplaced"},
}

// doneMessage says what a change that was made does now; flags are those of the read after it.
func doneMessage(pl *plan, flags []string) string {
	var held []string
	for _, f := range moveFlags {
		if slices.Contains(flags, f.flag) {
			held = append(held, f.holds)
		}
	}
	if len(held) > 0 && (pl.req.action == actionOutOSDs || pl.req.action == actionInOSDs) {
		verb := map[bool]string{true: " out", false: " in"}[pl.req.out()]
		return analysisIDs(pl.req.osds) + verb + ". Data waits until the flags are cleared: " + strings.Join(held, "; ") + "."
	}
	switch pl.req.action {
	case actionSetFlag:
		return string(pl.req.flag) + " is set. Clear it when the maintenance is over (Clear a flag); the check flag-left-set tells after two hours."
	case actionUnsetFlag:
		if pl.req.flag == cephcmd.FlagNoOut {
			return "noout is cleared. Setting it again does not bring back in an OSD that Ceph marked out meanwhile: mark it in."
		}
		return string(pl.req.flag) + " is cleared."
	case actionOutOSDs:
		return analysisIDs(pl.req.osds) + " out. Ceph moves their data now; mark them in to move it back."
	case actionInOSDs:
		return analysisIDs(pl.req.osds) + " in. Ceph moves data to them now. An out of them again waits a minute after this in, as after every in or out."
	}
	return fmt.Sprintf("Removed %d upmap entries.", len(pl.entries))
}

func undoOf(pl *plan) *undoRef {
	ids := make([]any, len(pl.req.osds))
	for i, id := range pl.req.osds {
		ids[i] = int64(id)
	}
	var u undoRef
	var w cephgate.Write
	var err error
	switch pl.req.action {
	case actionSetFlag:
		u = undoRef{Action: actionUnsetFlag, Input: map[string]any{"flag": string(pl.req.flag)}}
		w, err = cephgate.UnsetFlag(pl.req.flag)
	case actionUnsetFlag:
		u = undoRef{Action: actionSetFlag, Input: map[string]any{"flag": string(pl.req.flag)}}
		w, err = cephgate.SetFlag(pl.req.flag)
	case actionOutOSDs:
		u = undoRef{Action: actionInOSDs, Input: map[string]any{"osds": ids}}
		w, err = cephgate.In(pl.req.osds)
	case actionInOSDs:
		u = undoRef{Action: actionOutOSDs, Input: map[string]any{"osds": ids}}
		w, err = cephgate.Out(pl.req.osds)
	default:
		return nil
	}
	if err != nil {
		return nil
	}
	// The text is that of the typed write, by the gate's own renderer.
	u.Text = w.Words()
	return &u
}

func idsText(ids []int32) string {
	w := make([]string, len(ids))
	for i, id := range ids {
		w[i] = strconv.Itoa(int(id))
	}
	return strings.Join(w, " ")
}
