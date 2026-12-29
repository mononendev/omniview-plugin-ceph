package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/shelves"
)

// oneOfEach gives a value whose slices and maps hold one zero element at each depth. A pointer is set at every depth:
// the analyses always set those that an answer cannot leave out.
func oneOfEach(t reflect.Type, depth int) reflect.Value {
	v := reflect.New(t).Elem()
	if depth <= 0 && t.Kind() == reflect.Pointer {
		v.Set(reflect.New(t.Elem()))
	}
	if depth <= 0 && t.Kind() == reflect.Struct && t != timeType {
		for i := range t.NumField() {
			if f := t.Field(i); f.IsExported() && f.Type.Kind() == reflect.Pointer {
				v.Field(i).Set(reflect.New(f.Type.Elem()))
			}
		}
	}
	if depth <= 0 || t == timeType {
		return v
	}
	switch t.Kind() {
	case reflect.Pointer:
		v.Set(reflect.New(t.Elem()))
		v.Elem().Set(oneOfEach(t.Elem(), depth-1))
	case reflect.Slice:
		v.Set(reflect.Append(v, oneOfEach(t.Elem(), depth-1)))
	case reflect.Map:
		v.Set(reflect.MakeMap(t))
		v.SetMapIndex(reflect.New(t.Key()).Elem(), oneOfEach(t.Elem(), depth-1))
	case reflect.Struct:
		for i := range t.NumField() {
			if t.Field(i).IsExported() {
				v.Field(i).Set(oneOfEach(t.Field(i).Type, depth-1))
			}
		}
	}
	return v
}

// Go says nil for an empty list. The SDK refuses an answer with a null in place of a list, and the window then says only
// "This data could not be read.": every answer is taken with nothing in it, and with one empty element at each depth.
func TestAnAnswerWithNothingInItFollowsItsSchema(t *testing.T) {
	types := map[string]reflect.Type{
		actionSurvival:       reflect.TypeFor[survivalOutput](),
		actionNextActions:    reflect.TypeFor[nextActionsOutput](),
		actionExplainOSD:     reflect.TypeFor[analysis.OSDExplanation](),
		actionLocateObject:   reflect.TypeFor[analysis.Location](),
		actionLocatePG:       reflect.TypeFor[analysis.Location](),
		actionPoolPlacement:  reflect.TypeFor[analysis.PoolPlacement](),
		actionSimulateLoss:   reflect.TypeFor[analysis.LossReport](),
		actionShelves:        reflect.TypeFor[shelvesOutput](),
		actionShelvesRetry:   reflect.TypeFor[retryOutput](),
		actionReadFailure:    reflect.TypeFor[readFailureOutput](),
		actionPlanChange:     reflect.TypeFor[planOutput](),
		actionStorageImages:  reflect.TypeFor[imagesOutput](),
		actionStorageImage:   reflect.TypeFor[imageOutput](),
		actionStorageBuckets: reflect.TypeFor[bucketsOutput](),
		actionStorageBucket:  reflect.TypeFor[bucketOutput](),
		actionStorageUsers:   reflect.TypeFor[usersOutput](),
	}
	for _, d := range newHarness(t).provider.connectionActions().Actions {
		typ, ok := types[d.ID]
		if !ok {
			t.Errorf("action %s has no type here", d.ID)
			continue
		}
		if !reflect.DeepEqual(d.OutputSchema, actionSchemaOf(typ)) {
			t.Errorf("action %s answers another type than %s", d.ID, typ)
		}
		for depth := range 12 {
			value, err := answer(oneOfEach(typ, depth).Interface())
			if err != nil {
				t.Fatalf("%s: %v", d.ID, err)
			}
			if err := resource.ValidateActionOutput(d, value); err != nil {
				t.Errorf("%s, filled to depth %d: %v", d.ID, depth, err)
				break
			}
		}
	}
}

// A shelf in which no OSD has a disk is normal: the backplane of a server that boots from it.
func TestAShelfWithoutAnOSDIsAnAnswer(t *testing.T) {
	value, err := answer(shelvesOutput{Shelves: []shelves.Shelf{{ID: "enclosure/1", Name: "backplane"}}})
	if err != nil {
		t.Fatal(err)
	}
	native, err := resource.NativeFromValue(value)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(native)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Shelves []map[string]json.RawMessage `json:"shelves"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Shelves) != 1 || string(out.Shelves[0]["osds"]) != "[]" || string(out.Shelves[0]["states"]) != "{}" {
		t.Fatalf("%s", raw)
	}
}

func TestAnAnswerThatBreaksItsSchemaSaysSo(t *testing.T) {
	validator, err := resource.CompileSchema(sdkaction.Schema{
		Properties: map[string]sdkaction.SchemaProperty{"osds": {Type: sdkaction.SchemaArray, Items: &sdkaction.SchemaProperty{Type: sdkaction.SchemaInteger}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = checkedOutput(validator, mustValue(t, map[string]any{"osds": nil}))
	if codeOf(err) != "INTERNAL" || !strings.Contains(err.Error(), "(schema requires array)") || !strings.Contains(err.Error(), "fault of the plugin") {
		t.Fatalf("%v", err)
	}
}

// The window says one sentence for every failed read; the page asks the plugin why, for that read alone.
func TestAPageReadsWhyItsReadFailed(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "lab")
	pinned, _ := h.pinned(ctx, t, "lab")
	run := func(action string, input map[string]any) (map[string]any, error) {
		value, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "lab"}, Action: action, Input: mustValue(t, input)})
		if err != nil {
			return nil, err
		}
		native, err := resource.NativeFromValue(value)
		if err != nil {
			t.Fatal(err)
		}
		return native.(map[string]any), nil
	}
	why := func(action, input string) map[string]any {
		t.Helper()
		out, err := run(actionReadFailure, map[string]any{"action": action, "input": input, "at": 1})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := why(actionLocateObject, `{"pool":"none","name":"a"}`); out["known"] != false {
		t.Fatalf("nothing failed yet: %v", out)
	}
	if _, err := run(actionLocateObject, map[string]any{"pool": "none", "name": "a"}); err == nil {
		t.Fatal("a pool that is not there was found")
	}
	// The page's members may be in another order.
	if out := why(actionLocateObject, `{"name":"a","pool":"none"}`); out["known"] != true || !strings.Contains(out["message"].(string), "no pool of that name") {
		t.Fatalf("%v", out)
	}
	if out := why(actionLocateObject, `{"name":"b","pool":"none"}`); out["known"] != false {
		t.Fatalf("the reason of another read: %v", out)
	}
	if _, err := run(actionShelves, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if out := why(actionShelves, `{}`); out["known"] != false {
		t.Fatalf("a read that worked has a reason: %v", out)
	}
}

func TestFailedReadsAreBounded(t *testing.T) {
	var f failedReads
	for i := range 3 * maxFailedReads {
		f.keep(failedRead{key: strings.Repeat("x", i)})
	}
	if len(f.reads) != maxFailedReads {
		t.Fatalf("%d kept", len(f.reads))
	}
	last := strings.Repeat("x", 3*maxFailedReads-1)
	if _, ok := f.of(last); !ok {
		t.Fatal("the newest was dropped")
	}
	if f.forget(last); len(f.reads) != maxFailedReads-1 {
		t.Fatal("a read that works again keeps its reason")
	}
}

// A read that is cancelled has no reason to tell, and the reason of the run before is not its reason.
func TestACancelledReadForgetsTheReasonBefore(t *testing.T) {
	p := newHarness(t).provider
	s := &session{}
	key := readKeyOf(actionShelves, nil)
	s.failedReads.keep(failedRead{key: key, message: "an earlier reason"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	input := mustValue(t, map[string]any{})
	run := p.runKeptWith(nil, func(ctx context.Context, _ *session, _ resource.ActionRequest) (resource.Value, error) {
		return resource.Value{}, ctx.Err()
	})
	if _, err := run(ctx, s, resource.ActionRequest{Action: actionShelves, Input: input}); err == nil {
		t.Fatal("no error")
	}
	if _, ok := s.failedReads.of(key); ok {
		t.Fatal("the reason of an earlier run is told for a cancelled one")
	}
}

// The page takes a reason only for the code that the window shows. The SDK calls every error with a time limit in its
// chain a TIMEOUT, so what crosses the wire must carry the code of the kept reason and nothing of that chain.
func TestTheWindowSeesTheCodeOfTheKeptReason(t *testing.T) {
	p := newHarness(t).provider
	input := mustValue(t, map[string]any{})
	for name, cause := range map[string]error{
		"no answer in time": fmt.Errorf("%w: %w", &cephcmd.Error{Command: "status", Kind: cephcmd.KindUnavailable, TimeLimit: true}, context.DeadlineExceeded),
		"no sign of life":   fmt.Errorf("%w: %w", &cephcmd.Error{Command: "status", Kind: cephcmd.KindTransport}, context.DeadlineExceeded),
		"its own limit":     context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			s := &session{}
			_, err := p.runKeptWith(nil, func(context.Context, *session, resource.ActionRequest) (resource.Value, error) {
				return resource.Value{}, cause
			})(t.Context(), s, resource.ActionRequest{Action: actionShelves, Input: input})
			kept, ok := s.failedReads.of(readKeyOf(actionShelves, nil))
			if !ok || kept.message == "" || errors.Is(err, context.DeadlineExceeded) || codeOf(err) != kept.code {
				t.Fatalf("returned %v, kept %+v", err, kept)
			}
		})
	}
}
