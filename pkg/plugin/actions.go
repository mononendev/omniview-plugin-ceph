package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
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

// Action ids. An agent reads them as ceph_survival, ceph_next_actions, ceph_explain_osd and ceph_locate_object.
const (
	actionSurvival     = "survival"
	actionNextActions  = "next-actions"
	actionExplainOSD   = "explain-osd"
	actionLocateObject = "locate-object"

	// maxActionBytes bounds the JSON of an answer. The analyses bound their own lists; this is the last guard, and an
	// answer that exceeds it is refused with the way to narrow it, never cut.
	maxActionBytes = 512 << 10
	// maxObjectNameBytes is the longest object name RADOS accepts.
	maxObjectNameBytes = 4096
	analysisTimeout    = 60 * time.Second
)

// reportCache holds the analysis of the newest snapshot that was asked for, so that the actions of one snapshot run the
// analysis once. The analysis runs off the refresh path in its own goroutine, bounded by analysisTimeout and by the
// life of the session; no lock is held while it runs, and a caller whose context ends stops waiting without stopping
// it for the others.
type reportCache struct {
	mu    sync.Mutex
	rep   *flight[*analysis.Report]
	check *flight[*analysis.PlacementCheck]
}

// flight is one computation for one snapshot.
type flight[T any] struct {
	seq  uint64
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

// await returns the result of *slot for seq, starting the computation when there is none for seq or the last one
// failed. Only the newest snapshot is kept.
func await[T any](ctx context.Context, s *session, slot **flight[T], seq uint64, compute func(context.Context) (T, error)) (T, error) {
	s.reports.mu.Lock()
	f := *slot
	if f == nil || f.seq < seq || (f.seq == seq && f.finished() && f.err != nil) {
		f = &flight[T]{seq: seq, done: make(chan struct{})}
		*slot = f
		go func() {
			cctx, cancel := context.WithTimeout(s.life, analysisTimeout)
			defer cancel()
			f.val, f.err = compute(cctx)
			close(f.done)
		}()
	}
	s.reports.mu.Unlock()
	if f.seq != seq {
		// A newer snapshot was analysed meanwhile; this caller's snapshot is
		// older than the newest, so compute for it alone.
		cctx, cancel := context.WithTimeout(ctx, analysisTimeout)
		defer cancel()
		return compute(cctx)
	}
	select {
	case <-f.done:
		return f.val, f.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// placementCheck is the check of the engine against the cluster for the snapshot: the whole report holds it, and a
// question that needs only the check (where an object is) does not pay for the rest.
func (s *session) placementCheck(ctx context.Context, snap *cluster.Snapshot) (*analysis.PlacementCheck, error) {
	s.reports.mu.Lock()
	rep := s.reports.rep
	s.reports.mu.Unlock()
	if rep != nil && rep.seq == snap.Seq && rep.finished() && rep.err == nil {
		return rep.val.Check, nil
	}
	return await(ctx, s, &s.reports.check, snap.Seq, func(ctx context.Context) (*analysis.PlacementCheck, error) {
		return analysis.CheckPlacement(ctx, snap)
	})
}

func (s *session) report(ctx context.Context, snap *cluster.Snapshot) (*analysis.Report, error) {
	return await(ctx, s, &s.reports.rep, snap.Seq, func(ctx context.Context) (*analysis.Report, error) {
		return analysis.Analyze(ctx, snap, analysis.Options{})
	})
}

type survivalOutput struct {
	FSID  string                   `json:"fsid"`
	Seq   uint64                   `json:"seq"`
	Check *analysis.PlacementCheck `json:"check"`
	Pools []analysis.PoolSurvival  `json:"pools"`
}

type nextActionsOutput struct {
	FSID    string            `json:"fsid"`
	Seq     uint64            `json:"seq"`
	Actions []analysis.Action `json:"actions"`
}

func descriptor(id, label, icon, description string, params *sdkaction.Schema, output reflect.Type) sdkaction.Descriptor {
	return sdkaction.Descriptor{
		ID: id, Label: label, Icon: icon, Scope: sdkaction.ScopeConnection, Effect: sdkaction.EffectRead, Idempotent: true,
		Description: description, ParamsSchema: params, OutputSchema: actionSchemaOf(output),
		// A palette entry for a read with no target would be a command that shows nothing.
		Presentation: &sdkaction.Presentation{Palette: new(false), Agent: new(true)},
	}
}

func (p *provider) connectionActions() *resource.ConnectionActionRegistration[session] {
	closed := &sdkaction.Schema{AdditionalProperties: new(false)}
	return &resource.ConnectionActionRegistration[session]{
		Actions: []sdkaction.Descriptor{
			descriptor(actionSurvival, "What survives a failure", "shield",
				"Shows what survives the loss of one failure domain, for each pool. For each failure domain that the pool's CRUSH rule spreads over, such as host or rack, it says whether data stays available, io stops or data is lost, and how many placement groups are affected. It says how far the prediction can be trusted.",
				&sdkaction.Schema{
					Properties:           map[string]sdkaction.SchemaProperty{"pool": {Type: sdkaction.SchemaString, Description: "Only this pool, by name. Every pool when omitted.", MinLength: new(uint64(1))}},
					AdditionalProperties: new(false),
				}, reflect.TypeFor[survivalOutput]()),
			descriptor(actionNextActions, "Next actions", "list-checks",
				"Lists what an administrator should do next, most urgent first. It comes from the health checks and the analyses. The commands in it are text to read; this plugin never runs them.",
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
		},
		Action: p.runConnectionAction,
	}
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

func intParam(params map[string]any, key string) (int32, error) {
	v, present := params[key]
	if !present {
		return 0, invalidInput(key, "Required.")
	}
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

func answer(v any) (resource.Value, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return resource.Value{}, err
	}
	if len(raw) > maxActionBytes {
		return resource.Value{}, &resource.ResourceOperationError{
			Code: "RESOURCE_LIMIT", Title: "Answer too large", Message: "The answer is larger than this action returns. Narrow the question, for example to one pool.",
		}
	}
	return resource.JSONToValue(raw)
}

func (p *provider) runConnectionAction(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	switch req.Action {
	case actionSurvival:
		params, err := parameters(req.Input, "pool")
		if err != nil {
			return resource.Value{}, err
		}
		pool, err := textParam(params, "pool", false, 256)
		if err != nil {
			return resource.Value{}, err
		}
		rep, err := s.report(ctx, snap)
		if err != nil {
			return resource.Value{}, err
		}
		out := survivalOutput{FSID: rep.FSID, Seq: rep.Seq, Check: rep.Check, Pools: []analysis.PoolSurvival{}}
		if rep.Survival != nil {
			out.Pools = rep.Survival.Pools
		}
		if pool != "" {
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
		rep, err := s.report(ctx, snap)
		if err != nil {
			return resource.Value{}, err
		}
		return answer(nextActionsOutput{FSID: rep.FSID, Seq: rep.Seq, Actions: nonNil(rep.Actions)})
	case actionExplainOSD:
		params, err := parameters(req.Input, "osd")
		if err != nil {
			return resource.Value{}, err
		}
		id, err := intParam(params, "osd")
		if err != nil {
			return resource.Value{}, err
		}
		rep, err := s.report(ctx, snap)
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
		if snap.Placement() == nil {
			return resource.Value{}, &resource.ResourceOperationError{
				Code: "UNAVAILABLE", Title: "No placement maps", Message: "The OSD map and the CRUSH map of this cluster are not loaded, so placement cannot be computed.",
			}
		}
		check, err := s.placementCheck(ctx, snap)
		if err != nil {
			return resource.Value{}, err
		}
		location, err := analysis.LocateObject(ctx, snap, check, pool, namespace, name)
		if errors.Is(err, analysis.ErrNoPool) {
			return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This cluster has no pool of that name."}
		}
		if err != nil {
			return resource.Value{}, err
		}
		return answer(location)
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
	switch {
	case t == timeType:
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
