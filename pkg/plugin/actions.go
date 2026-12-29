package plugin

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// The read actions give the results of pkg/analysis for a window and for an agent alike. Every action reads the newest
// snapshot and changes nothing; the commands that a result suggests are text to show, which the plugin never runs.

// Action ids. An agent reads them with the plugin's prefix and underscores, such as ceph_survival and
// ceph_simulate_loss.
const (
	actionSurvival      = "survival"
	actionNextActions   = "next_actions"
	actionExplainOSD    = "explain_osd"
	actionLocateObject  = "locate_object"
	actionLocatePG      = "locate_pg"
	actionPoolPlacement = "pool_placement"
	actionSimulateLoss  = "simulate_loss"

	// maxActionBytes bounds the JSON of an answer. The analyses bound their own lists; this is the last guard, and an
	// answer that exceeds it is refused with the way to narrow it, never cut.
	maxActionBytes = 512 << 10
	// maxObjectNameBytes is the longest object name RADOS accepts.
	maxObjectNameBytes = 4096
	maxNameBytes       = 256
	analysisTimeout    = 60 * time.Second
	// followInterval is the shortest time between two runs that a change of the cluster causes: the usage of the OSDs
	// changes with every refresh, and an answer that is a few seconds old is still right.
	followInterval = 15 * time.Second
)

// followed are the types whose records an answer depends on: every analysis reads the whole snapshot. A window that
// shows an answer runs the action again when one of them changes, and never on a timer.
var followed = []string{typeCluster, typeOSD, typePool, typeBucket, typeRule, typePG}

// reportCache holds the analysis of the newest snapshot, so that the actions of one snapshot run it once. Only the
// newest snapshot of the session is analysed, and one analysis runs at a time for each connection: a caller that
// arrives while an older snapshot is analysed waits for that run to end and then shares the run of the newest. The
// analysis runs off the refresh path in its own goroutine, bounded by analysisTimeout and by the life of the session;
// no lock is held while it runs, and a caller whose context ends stops waiting without stopping it for the others.
type reportCache struct {
	mu    sync.Mutex // guards rep and check
	run   sync.Mutex // held while an analysis runs
	rep   *flight[*analysis.Report]
	check *flight[*analysis.PlacementCheck]
}

// flight is one computation for one snapshot.
type flight[T any] struct {
	snap *cluster.Snapshot
	done chan struct{}
	val  T
	err  error
}

func (f *flight[T]) finished() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// analysed returns compute's result for the newest snapshot of the session, and that snapshot.
func analysed[T any](ctx context.Context, s *session, slot **flight[T], compute func(context.Context, *cluster.Snapshot) (T, error)) (*cluster.Snapshot, T, error) {
	var zero T
	for {
		snap, err := s.newest()
		if err != nil {
			return nil, zero, err
		}
		s.reports.mu.Lock()
		f := *slot
		if f != nil && !f.finished() && f.snap.Seq < snap.Seq {
			// An older snapshot is analysed or waits for its turn (and then takes the newest): wait, then look again.
			s.reports.mu.Unlock()
			select {
			case <-f.done:
				continue
			case <-ctx.Done():
				return nil, zero, ctx.Err()
			}
		}
		if f == nil || f.snap.Seq < snap.Seq || (f.finished() && f.err != nil) {
			f = &flight[T]{snap: snap, done: make(chan struct{})}
			*slot = f
			go func() {
				defer close(f.done)
				s.reports.run.Lock()
				defer s.reports.run.Unlock()
				// Snapshots that arrived while this run waited are not analysed one by one: take the newest.
				if newest, err := s.newest(); err == nil {
					s.reports.mu.Lock()
					if newest.Seq > f.snap.Seq {
						f.snap = newest
					}
					s.reports.mu.Unlock()
				}
				cctx, cancel := context.WithTimeout(s.life, analysisTimeout)
				defer cancel()
				f.val, f.err = compute(cctx, f.snap)
			}()
		}
		s.reports.mu.Unlock()
		select {
		case <-f.done:
			return f.snap, f.val, f.err
		case <-ctx.Done():
			return nil, zero, ctx.Err()
		}
	}
}

// placementCheck is the check of the engine against the cluster for the newest snapshot: the whole report holds it,
// and a question that needs only the check (where an object is) does not pay for the rest.
func (s *session) placementCheck(ctx context.Context) (*cluster.Snapshot, *analysis.PlacementCheck, error) {
	snap, err := s.newest()
	if err != nil {
		return nil, nil, err
	}
	s.reports.mu.Lock()
	rep := s.reports.rep
	s.reports.mu.Unlock()
	if rep != nil && rep.snap.Seq == snap.Seq && rep.finished() && rep.err == nil {
		s.placements.Note(rep.snap, rep.val.Check)
		return rep.snap, rep.val.Check, nil
	}
	checked, check, err := analysed(ctx, s, &s.reports.check, func(ctx context.Context, snap *cluster.Snapshot) (*analysis.PlacementCheck, error) {
		return analysis.CheckPlacement(ctx, snap)
	})
	if err == nil {
		s.placements.Note(checked, check)
	}
	return checked, check, err
}

// report is the analysis of the newest snapshot.
func (s *session) report(ctx context.Context) (*cluster.Snapshot, *analysis.Report, error) {
	return analysed(ctx, s, &s.reports.rep, func(ctx context.Context, snap *cluster.Snapshot) (*analysis.Report, error) {
		return analysis.Analyze(ctx, snap, analysis.Options{})
	})
}

// simulate runs one simulation at a time for each connection, so that a caller that asks again and again does not pile
// up work. It ends with the call, with the session, or after analysisTimeout.
func (s *session) simulate(ctx context.Context, req analysis.LossRequest) (*analysis.LossReport, error) {
	snap, check, err := s.placementCheck(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, analysisTimeout)
	defer cancel()
	defer context.AfterFunc(s.life, cancel)()
	select {
	case s.simulations <- struct{}{}:
		defer func() { <-s.simulations }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return analysis.SimulateLoss(ctx, snap, check, req)
}

type survivalOutput struct {
	// Data says how current the parts behind the answer are.
	Data  cluster.Freshness        `json:"data"`
	FSID  string                   `json:"fsid"`
	Seq   uint64                   `json:"seq"`
	Check *analysis.PlacementCheck `json:"check"`
	// IOStopped says that the pause flags stop client I/O now, whatever survives a loss.
	IOStopped string                  `json:"io_stopped,omitempty"`
	Pools     []analysis.PoolSurvival `json:"pools"`
}

type nextActionsOutput struct {
	Data    cluster.Freshness `json:"data"`
	FSID    string            `json:"fsid"`
	Seq     uint64            `json:"seq"`
	Actions []analysis.Action `json:"actions"`
	// Accepted are the risks of the design that a person accepted for this cluster, with what each hides now. Their
	// actions are not in Actions.
	Accepted []analysis.AcceptedView `json:"accepted"`
	// AcceptedFile is the file that holds them; AcceptedProblem says why it accepts nothing, when it cannot be read.
	AcceptedFile    string `json:"accepted_file,omitempty"`
	AcceptedProblem string `json:"accepted_problem,omitempty"`
}

func descriptor(id, label, icon, description string, params *sdkaction.Schema, output reflect.Type) sdkaction.Descriptor {
	return sdkaction.Descriptor{
		ID: id, Label: label, Icon: icon, Scope: sdkaction.ScopeConnection, Effect: sdkaction.EffectRead, Idempotent: true,
		Description: description, ParamsSchema: params, OutputSchema: actionSchemaOf(output),
		// A palette entry for a read with no target would be a command that shows nothing.
		Presentation:  &sdkaction.Presentation{Palette: new(false), Agent: new(true)},
		Follows:       &sdkaction.Follows{Types: followed, Where: sdkaction.FollowEverywhere},
		MinIntervalMs: uint32(followInterval.Milliseconds()),
	}
}

func (p *provider) connectionActions() *resource.ConnectionActionRegistration[session] {
	closed := &sdkaction.Schema{AdditionalProperties: new(false)}
	registration := &resource.ConnectionActionRegistration[session]{
		Actions: append([]sdkaction.Descriptor{
			readFailureDescriptor(),
			descriptor(actionSurvival, "What survives a failure", "shield",
				"Shows what survives the loss of the disks of one failure domain, for each pool. For OSDs, hosts and each higher level of the CRUSH hierarchy it says whether data stays available, io stops or data is lost, and how many placement groups are affected. A server that fails without its disks stops io and loses no data. It says how far the prediction can be trusted.",
				&sdkaction.Schema{
					Properties:           map[string]sdkaction.SchemaProperty{"pool": {Type: sdkaction.SchemaString, Description: "Only this pool, by name. Every pool when omitted.", MinLength: new(uint64(1))}},
					AdditionalProperties: new(false),
				}, reflect.TypeFor[survivalOutput]()),
			descriptor(actionNextActions, "Next actions", "list-checks",
				"Lists what an administrator should do next, most urgent first. It comes from the health checks and the analyses. The commands in it are text to read; this plugin never runs them. Risks of the design that a person accepted are listed under accepted instead, with what each hides; a fault of now is never hidden.",
				closed, reflect.TypeFor[nextActionsOutput]()),
			descriptor(actionExplainOSD, "Explain OSD", "hard-drive",
				"Explains one OSD. It gives its state, its place in the CRUSH hierarchy, what it holds for each pool, whether it is full or unbalanced and why, the problem placement groups that involve it, and the next actions that name it.",
				&sdkaction.Schema{
					Properties:           map[string]sdkaction.SchemaProperty{"osd": {Type: sdkaction.SchemaInteger, Description: "The id of the OSD, such as 3 for osd.3.", Minimum: sdkaction.Number("0")}},
					Required:             []string{"osd"},
					AdditionalProperties: new(false),
				}, reflect.TypeFor[analysis.OSDExplanation]()),
			descriptor(actionLocateObject, "Locate object", "search",
				"Computes where an object is stored. It gives the placement group and the OSDs, hosts and CRUSH path of each copy or shard. The object name is used only for the hash and is not returned or logged.",
				&sdkaction.Schema{
					Properties: map[string]sdkaction.SchemaProperty{
						"pool":      {Type: sdkaction.SchemaString, Description: "The name of the pool.", MinLength: new(uint64(1))},
						"name":      {Type: sdkaction.SchemaString, Description: "The name of the object.", MinLength: new(uint64(1))},
						"namespace": {Type: sdkaction.SchemaString, Description: "The RADOS namespace of the object. The default namespace when omitted."},
					},
					Required:             []string{"pool", "name"},
					AdditionalProperties: new(false),
				}, reflect.TypeFor[analysis.Location]()),
			descriptor(actionLocatePG, "Locate placement group", "search",
				"Computes where a placement group is stored. It gives the OSDs that the CRUSH rule chooses, the up set and the acting set, with the host and CRUSH path of each copy or chunk.",
				&sdkaction.Schema{
					Properties:           map[string]sdkaction.SchemaProperty{"pg": {Type: sdkaction.SchemaString, Description: "The id of the placement group, such as 3.1f.", MinLength: new(uint64(1))}},
					Required:             []string{"pg"},
					AdditionalProperties: new(false),
				}, reflect.TypeFor[analysis.Location]()),
			descriptor(actionPoolPlacement, "Pool placement", "chart-pie",
				"Shows on which OSDs the copies or chunks of one pool are now, with the number of placement groups on each OSD and how many of them it leads. A pool on more than 2,000 OSDs comes in pages: ask again with after set to next_after.",
				&sdkaction.Schema{
					Properties: map[string]sdkaction.SchemaProperty{
						"pool":  {Type: sdkaction.SchemaString, Description: "The name of the pool.", MinLength: new(uint64(1))},
						"after": {Type: sdkaction.SchemaInteger, Description: "Give the OSDs with an id above this one: next_after of the previous answer when it was truncated."},
						"epoch": {Type: sdkaction.SchemaInteger, Description: "The epoch of the previous page: the answer says epoch_changed when it is from another OSD map, and the pages do not fit together."},
					},
					Required:             []string{"pool"},
					AdditionalProperties: new(false),
				}, reflect.TypeFor[analysis.PoolPlacement]()),
			descriptor(actionSimulateLoss, "Simulate a failure", "triangle-alert",
				"Predicts what happens when a set of OSDs, CRUSH buckets or physical groups is away at the same time. Nothing is changed. For each pool it says whether io continues, io stops, data may be lost or data is lost, or that it cannot tell, with placement group counts and examples. For lost disks it also gives the state after recovery: how much data moves, which OSDs pass a full ratio, and which placement groups cannot get all copies back.",
				&sdkaction.Schema{
					Properties: map[string]sdkaction.SchemaProperty{
						"mode": {Type: sdkaction.SchemaString, Enum: []string{string(analysis.LossOutage), string(analysis.LossPermanent)},
							Description: "outage: the OSDs return with their data before Ceph rebuilds it, as after a restart of a server. permanent: the disks are lost and Ceph rebuilds the data elsewhere."},
						"osds": {Type: sdkaction.SchemaArray, Description: "Ids of OSDs, such as 3 for osd.3.",
							Items: &sdkaction.SchemaProperty{Type: sdkaction.SchemaInteger, Minimum: sdkaction.Number("0")}},
						"buckets": {Type: sdkaction.SchemaArray, Description: "Names of CRUSH buckets of any type, such as a host or a rack. Every OSD below them is lost.",
							Items: &sdkaction.SchemaProperty{Type: sdkaction.SchemaString, MinLength: new(uint64(1))}},
						"groups": {Type: sdkaction.SchemaArray, Description: "Physical groups that CRUSH does not know, such as a disk shelf that several hosts share, with the ids of their OSDs.",
							Items: &sdkaction.SchemaProperty{
								Type: sdkaction.SchemaObject,
								Properties: map[string]sdkaction.SchemaProperty{
									"name": {Type: sdkaction.SchemaString, Description: "What the group is called.", MinLength: new(uint64(1))},
									"osds": {Type: sdkaction.SchemaArray, Description: "Ids of the OSDs in the group.",
										Items: &sdkaction.SchemaProperty{Type: sdkaction.SchemaInteger, Minimum: sdkaction.Number("0")}},
								},
								Required:             []string{"name", "osds"},
								AdditionalProperties: new(false),
							}},
						"other_osds_may_be_on_the_disks": {Type: sdkaction.SchemaBoolean,
							Description: "true when other OSDs than those named may be on the lost disks, such as OSDs of a shelf that are not placed. For permanent, placement groups that are not active then count as possibly needing them (down_may_need)."},
					},
					Required:             []string{"mode"},
					AdditionalProperties: new(false),
				}, reflect.TypeFor[analysis.LossReport]()),
		}, append(append(shelvesDescriptors(), planDescriptor()), storageActionDescriptors()...)...),
	}
	outputs := make(map[string]*sdkaction.Validator, len(registration.Actions))
	for _, d := range registration.Actions {
		validator, err := resource.CompileSchema(*d.OutputSchema)
		if err != nil {
			panic("the output schema of action " + d.ID + ": " + err.Error())
		}
		outputs[d.ID] = validator
	}
	registration.Action = p.runKept(outputs)
	return registration
}

func invalidInput(field, message string) error {
	e := &resource.ResourceOperationError{Code: "INVALID_INPUT", Title: "Invalid parameters", Message: message}
	if field != "" {
		e.Fields = map[string]string{"/" + field: message}
	}
	return e
}

// parameters reads the input object. Only the named parameters are accepted.
func parameters(input resource.Value, allowed ...string) (map[string]any, error) {
	if input.Kind == "" || input.Kind == "null" {
		return map[string]any{}, nil
	}
	native, err := resource.NativeFromValue(input)
	if err != nil {
		return nil, invalidInput("", "The parameters cannot be read.")
	}
	params, ok := native.(map[string]any)
	if !ok {
		return nil, invalidInput("", "The parameters must be an object.")
	}
	for key := range params {
		if !slices.Contains(allowed, key) {
			return nil, invalidInput(key, "Unknown parameter.")
		}
	}
	return params, nil
}

func textParam(params map[string]any, key string, required bool, max int) (string, error) {
	v, present := params[key]
	if !present {
		if required {
			return "", invalidInput(key, "Required.")
		}
		return "", nil
	}
	s, ok := v.(string)
	switch {
	case !ok:
		return "", invalidInput(key, "Must be text.")
	case required && s == "":
		return "", invalidInput(key, "Must not be empty.")
	case len(s) > max || strings.ContainsRune(s, 0):
		return "", invalidInput(key, "Is too long or holds a NUL character.")
	}
	return s, nil
}

// optionalInt reads an integer that may be absent (then def).
func optionalInt(params map[string]any, key string, def int32) (int32, error) {
	v, present := params[key]
	if !present {
		return def, nil
	}
	return wholeNumber(v, key)
}

func intParam(params map[string]any, key string) (int32, error) {
	v, present := params[key]
	if !present {
		return 0, invalidInput(key, "Required.")
	}
	return wholeNumber(v, key)
}

// listParam reads an array of at most max items. An absent one is empty.
func listParam[T any](params map[string]any, key string, max int, item func(v any, key string) (T, error)) ([]T, error) {
	v, present := params[key]
	if !present {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, invalidInput(key, "Must be a list.")
	}
	if len(list) > max {
		return nil, invalidInput(key, "Has more than "+strconv.Itoa(max)+" items.")
	}
	out := make([]T, 0, len(list))
	for _, v := range list {
		x, err := item(v, key)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, nil
}

func nameItem(v any, key string) (string, error) {
	return textParam(map[string]any{key: v}, key, true, maxNameBytes)
}

func groupItem(v any, key string) (analysis.LossGroup, error) {
	group, ok := v.(map[string]any)
	if !ok {
		return analysis.LossGroup{}, invalidInput(key, "Each group must be an object with a name and osds.")
	}
	for member := range group {
		if member != "name" && member != "osds" {
			return analysis.LossGroup{}, invalidInput(key, "A group has only a name and osds.")
		}
	}
	name, ok := group["name"].(string)
	if !ok {
		return analysis.LossGroup{}, invalidInput(key, "Each group needs a name.")
	}
	if _, err := nameItem(name, key); err != nil {
		return analysis.LossGroup{}, err
	}
	if _, present := group["osds"]; !present {
		return analysis.LossGroup{}, invalidInput(key, "Each group needs osds.")
	}
	osds, err := listParam(map[string]any{key: group["osds"]}, key, analysis.MaxLossOSDs, wholeNumber)
	return analysis.LossGroup{Name: name, OSDs: osds}, err
}

func lossRequest(input resource.Value) (analysis.LossRequest, error) {
	var req analysis.LossRequest
	params, err := parameters(input, "mode", "osds", "buckets", "groups", "other_osds_may_be_on_the_disks")
	if err != nil {
		return req, err
	}
	if v, present := params["other_osds_may_be_on_the_disks"]; present {
		if req.OtherOSDsMayBeOnTheDisks, present = v.(bool); !present {
			return req, invalidInput("other_osds_may_be_on_the_disks", "Must be true or false.")
		}
	}
	mode, err := textParam(params, "mode", true, maxNameBytes)
	if err != nil {
		return req, err
	}
	req.Mode = analysis.LossMode(mode)
	if req.OSDs, err = listParam(params, "osds", analysis.MaxLossOSDs, wholeNumber); err != nil {
		return req, err
	}
	if req.Buckets, err = listParam(params, "buckets", analysis.MaxLossBuckets, nameItem); err != nil {
		return req, err
	}
	req.Groups, err = listParam(params, "groups", analysis.MaxLossGroups, groupItem)
	return req, err
}

// placementError is the public form of an error of the placement questions.
func placementError(err error) error {
	var input *analysis.LossInputError
	switch {
	case errors.As(err, &input):
		code, title := "INVALID_INPUT", "Invalid parameters"
		if input.Missing {
			code, title = "NOT_FOUND", "Not found"
		}
		return &resource.ResourceOperationError{Code: code, Title: title, Message: "In " + input.Field + ": " + input.Message + ".",
			Fields: map[string]string{"/" + input.Field: input.Message}}
	case errors.Is(err, analysis.ErrNoMaps):
		return &resource.ResourceOperationError{
			Code: "UNAVAILABLE", Title: "No placement maps", Message: "The OSD map and the CRUSH map of this cluster are not loaded, so placement cannot be computed.",
		}
	case errors.Is(err, analysis.ErrNoPool):
		return &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This cluster has no pool of that name."}
	case errors.Is(err, analysis.ErrNoPG):
		return &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This cluster has no placement group with that id."}
	}
	return err
}

func wholeNumber(v any, key string) (int32, error) {
	var n int64
	switch x := v.(type) {
	case int64:
		n = x
	case uint64:
		if x > 1<<31-1 {
			return 0, invalidInput(key, "Is too large.")
		}
		n = int64(x)
	case float64:
		n = int64(x)
		if float64(n) != x {
			return 0, invalidInput(key, "Must be a whole number.")
		}
	default:
		return 0, invalidInput(key, "Must be a whole number.")
	}
	if n < 0 || n > 1<<31-1 {
		return 0, invalidInput(key, "Must be from 0 to 2147483647.")
	}
	return int32(n), nil
}

// answer writes the JSON of an action's answer. A nil slice or map is an empty one: the schemas of the answers have no
// null, and the SDK refuses an answer that breaks its schema.
func answer(v any) (resource.Value, error) {
	raw, err := jsonv2.Marshal(v, json.DefaultOptionsV1(), jsonv2.FormatNilSliceAsNull(false), jsonv2.FormatNilMapAsNull(false))
	if err != nil {
		return resource.Value{}, err
	}
	if len(raw) > maxActionBytes {
		return resource.Value{}, &resource.ResourceOperationError{
			Code: "RESOURCE_LIMIT", Title: "Answer too large", Message: "The answer is larger than the " + strconv.Itoa(maxActionBytes>>10) + " KiB that an action returns.",
		}
	}
	return resource.JSONToValue(raw)
}

func (p *provider) runConnectionAction(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
	if _, err := s.newest(); err != nil {
		return resource.Value{}, err
	}
	switch req.Action {
	case actionPlanChange:
		return p.planChangeAction(ctx, s, req)
	case actionSurvival:
		params, err := parameters(req.Input, "pool")
		if err != nil {
			return resource.Value{}, err
		}
		pool, err := textParam(params, "pool", false, 256)
		if err != nil {
			return resource.Value{}, err
		}
		snap, rep, err := s.report(ctx)
		if err != nil {
			return resource.Value{}, err
		}
		out := survivalOutput{FSID: rep.FSID, Data: rep.Survival.Data, Seq: rep.Seq, Check: rep.Check, Pools: []analysis.PoolSurvival{}}
		if rep.Survival != nil {
			out.Pools, out.IOStopped = rep.Survival.Pools, rep.Survival.IOStopped
		}
		if pool != "" {
			if err := analysis.NeedOSDMap(snap); err != nil {
				return resource.Value{}, err
			}
			out.Pools = slices.DeleteFunc(slices.Clone(out.Pools), func(ps analysis.PoolSurvival) bool { return ps.Name != pool })
			if len(out.Pools) == 0 {
				return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This cluster has no pool of that name."}
			}
		}
		return answer(out)
	case actionNextActions:
		if _, err := parameters(req.Input); err != nil {
			return resource.Value{}, err
		}
		snap, rep, err := s.report(ctx)
		if err != nil {
			return resource.Value{}, err
		}
		st := s.acceptedOf(rep.FSID)
		judged := analysis.JudgeAccepted(snap, rep.Risks, st.list)
		titles := make(map[string]string, len(rep.Actions))
		for _, a := range rep.Actions {
			titles[a.ID] = a.Title
		}
		return answer(nextActionsOutput{Data: rep.Data, FSID: rep.FSID, Seq: rep.Seq,
			Actions:  nonNil(analysis.WithAcceptances(rep.Actions, judged, analysis.Offers(snap, rep.Survival, rep.Risks))),
			Accepted: analysis.AcceptedViews(st.list, judged, titles), AcceptedFile: st.path, AcceptedProblem: st.problem})
	case actionExplainOSD:
		params, err := parameters(req.Input, "osd")
		if err != nil {
			return resource.Value{}, err
		}
		id, err := intParam(params, "osd")
		if err != nil {
			return resource.Value{}, err
		}
		snap, rep, err := s.report(ctx)
		if err != nil {
			return resource.Value{}, err
		}
		explanation, err := analysis.ExplainOSD(ctx, snap, rep, id)
		if errors.Is(err, analysis.ErrNoOSD) {
			return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This cluster has no OSD with that id."}
		}
		if err != nil {
			return resource.Value{}, err
		}
		return answer(explanation)
	case actionLocateObject:
		params, err := parameters(req.Input, "pool", "name", "namespace")
		if err != nil {
			return resource.Value{}, err
		}
		pool, err := textParam(params, "pool", true, 256)
		if err != nil {
			return resource.Value{}, err
		}
		name, err := textParam(params, "name", true, maxObjectNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		namespace, err := textParam(params, "namespace", false, maxObjectNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		snap, check, err := s.placementCheck(ctx)
		if err != nil {
			return resource.Value{}, err
		}
		location, err := analysis.LocateObject(ctx, snap, check, pool, namespace, name)
		if err != nil {
			return resource.Value{}, placementError(err)
		}
		return answer(location)
	case actionLocatePG:
		params, err := parameters(req.Input, "pg")
		if err != nil {
			return resource.Value{}, err
		}
		pg, err := textParam(params, "pg", true, maxNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		snap, check, err := s.placementCheck(ctx)
		if err != nil {
			return resource.Value{}, err
		}
		location, err := analysis.LocatePG(ctx, snap, check, pg)
		if err != nil {
			return resource.Value{}, placementError(err)
		}
		return answer(location)
	case actionPoolPlacement:
		params, err := parameters(req.Input, "pool", "after", "epoch")
		if err != nil {
			return resource.Value{}, err
		}
		pool, err := textParam(params, "pool", true, maxNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		after, err := optionalInt(params, "after", -1)
		if err != nil {
			return resource.Value{}, err
		}
		epoch, err := optionalInt(params, "epoch", -1)
		if err != nil {
			return resource.Value{}, err
		}
		snap, check, err := s.placementCheck(ctx)
		if err != nil {
			return resource.Value{}, err
		}
		placed, err := analysis.PlacePool(ctx, snap, check, pool, after)
		if err != nil {
			return resource.Value{}, placementError(err)
		}
		placed.EpochChanged = epoch >= 0 && uint32(epoch) != placed.Epoch
		return answer(placed)
	case actionShelves, actionShelvesRetry:
		return s.runShelvesAction(ctx, req)
	case actionSimulateLoss:
		loss, err := lossRequest(req.Input)
		if err != nil {
			return resource.Value{}, err
		}
		report, err := s.simulate(ctx, loss)
		if err != nil {
			return resource.Value{}, placementError(err)
		}
		return answer(report)
	}
	if out, handled, err := p.runStorageAction(ctx, s, req); handled {
		return out, err
	}
	return resource.Value{}, resource.NewError("UNSUPPORTED", "This connection has no action "+req.Action+".")
}

// actionSchemaOf describes the JSON of a Go type in the schema subset of actions: one object at the root, and nested
// objects, arrays and primitives. A member that is a map or has no fixed shape is an open object.
func actionSchemaOf(t reflect.Type) *sdkaction.Schema {
	prop := propertyOf(t)
	return &sdkaction.Schema{Properties: prop.Properties, Required: prop.Required}
}

func propertyOf(t reflect.Type) sdkaction.SchemaProperty {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == timeType {
		return sdkaction.SchemaProperty{Type: sdkaction.SchemaString}
	}
	switch t.Kind() {
	case reflect.String:
		return sdkaction.SchemaProperty{Type: sdkaction.SchemaString}
	case reflect.Bool:
		return sdkaction.SchemaProperty{Type: sdkaction.SchemaBoolean}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return sdkaction.SchemaProperty{Type: sdkaction.SchemaInteger}
	case reflect.Float32, reflect.Float64:
		return sdkaction.SchemaProperty{Type: sdkaction.SchemaNumber}
	case reflect.Slice, reflect.Array:
		items := propertyOf(t.Elem())
		return sdkaction.SchemaProperty{Type: sdkaction.SchemaArray, Items: &items}
	case reflect.Struct:
		properties := map[string]sdkaction.SchemaProperty{}
		var required []string
		collectProperties(t, properties, &required)
		return sdkaction.SchemaProperty{Type: sdkaction.SchemaObject, Properties: properties, Required: required}
	}
	return sdkaction.SchemaProperty{Type: sdkaction.SchemaObject}
}

func collectProperties(t reflect.Type, properties map[string]sdkaction.SchemaProperty, required *[]string) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
			collectProperties(f.Type, properties, required)
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		properties[name] = propertyOf(f.Type)
		if !strings.Contains(options, "omitempty") && !strings.Contains(options, "omitzero") {
			*required = append(*required, name)
		}
	}
}
