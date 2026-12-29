package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sync"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
)

// actionReadFailure answers why the last run of a read action failed, in the plugin's words. A host shows a sentence of
// its own for every failed read ("This data could not be read."), so a page asks here for the reason.
const actionReadFailure = "read-failure"

// maxFailedReads bounds the failures that a session keeps: a page asks for a reason right after its read failed.
const maxFailedReads = 64

type failedRead struct {
	key     string
	code    string
	title   string
	message string
}

// failedReads keeps why the last run of each read of a session failed, by action and input, until that read works.
type failedReads struct {
	mu    sync.Mutex
	reads []failedRead // the oldest first
}

func (f *failedReads) forget(key string) {
	f.mu.Lock()
	f.reads = slices.DeleteFunc(f.reads, func(r failedRead) bool { return r.key == key })
	f.mu.Unlock()
}

func (f *failedReads) keep(r failedRead) {
	f.mu.Lock()
	f.reads = slices.DeleteFunc(f.reads, func(old failedRead) bool { return old.key == r.key })
	if len(f.reads) == maxFailedReads {
		f.reads = slices.Delete(f.reads, 0, 1)
	}
	f.reads = append(f.reads, r)
	f.mu.Unlock()
}

func (f *failedReads) of(key string) (failedRead, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.reads {
		if r.key == key {
			return r, true
		}
	}
	return failedRead{}, false
}

// readKeyOf names a read: the action and its input, with the members in one order.
func readKeyOf(action string, input any) string {
	if input == nil {
		input = map[string]any{}
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return action
	}
	return action + " " + string(raw)
}

type readFailureOutput struct {
	// Known: the plugin knows why the last run of this read failed.
	Known   bool   `json:"known"`
	Code    string `json:"code"`
	Title   string `json:"title"`
	Message string `json:"message"`
}

func readFailureDescriptor() sdkaction.Descriptor {
	return sdkaction.Descriptor{
		ID: actionReadFailure, Label: "Why a read failed", Icon: "circle-alert", Hidden: true,
		Description: "Says why the last run of a read action of this connection failed. For the page that shows the failure.",
		Scope:       sdkaction.ScopeConnection, Effect: sdkaction.EffectRead, Presentation: notForAgents(),
		ParamsSchema: &sdkaction.Schema{
			Properties: map[string]sdkaction.SchemaProperty{
				"action": {Type: sdkaction.SchemaString, Description: "The id of the action that failed.", MinLength: new(uint64(1))},
				"input":  {Type: sdkaction.SchemaString, Description: "The input of that action, as JSON."},
				"at":     {Type: sdkaction.SchemaInteger, Description: "Another number for each failure that the page saw: each failure is one question."},
			},
			Required:             []string{"action", "input"},
			AdditionalProperties: new(false),
		},
		OutputSchema: actionSchemaOf(reflect.TypeFor[readFailureOutput]()),
	}
}

func (s *session) readFailure(input resource.Value) (resource.Value, error) {
	params, err := parameters(input, "action", "input", "at")
	if err != nil {
		return resource.Value{}, err
	}
	action, err := textParam(params, "action", true, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	text, err := textParam(params, "input", true, maxActionBytes)
	if err != nil {
		return resource.Value{}, err
	}
	var asked map[string]any
	if err := json.Unmarshal([]byte(text), &asked); err != nil {
		return resource.Value{}, invalidInput("input", "Must be a JSON object.")
	}
	r, ok := s.failedReads.of(readKeyOf(action, asked))
	return answer(readFailureOutput{Known: ok, Code: r.code, Title: r.title, Message: r.message})
}

// runKept runs a connection action and keeps why it failed. An answer that its own schema refuses is a failure too: the
// SDK would refuse it after the action, with words that say nothing.
func (p *provider) runKept(outputs map[string]*sdkaction.Validator) runAction {
	return p.runKeptWith(outputs, p.runConnectionAction)
}

type runAction func(context.Context, *session, resource.ActionRequest) (resource.Value, error)

func (p *provider) runKeptWith(outputs map[string]*sdkaction.Validator, run runAction) runAction {
	return func(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
		if req.Action == actionReadFailure {
			return s.readFailure(req.Input)
		}
		value, err := run(ctx, s, req)
		if err == nil {
			err = checkedOutput(outputs[req.Action], value)
		}
		key := req.Action
		if native, nativeErr := resource.NativeFromValue(req.Input); nativeErr == nil {
			key = readKeyOf(req.Action, native)
		}
		switch {
		case err == nil:
			s.failedReads.forget(key)
			return value, nil
		case errors.Is(err, context.Canceled):
			// Nobody knows why this run failed; the reason of an earlier run is not its reason.
			s.failedReads.forget(key)
			return resource.Value{}, err
		}
		op := &resource.ResourceOperationError{Code: "PROVIDER_ERROR", Title: "Could not be read", Message: "The cluster could not be read."}
		_ = errors.As(classifier{}.classify(err), &op)
		// The page takes the reason only for the code that it sees. The SDK gives an error with a time limit anywhere in
		// its chain, and any error of a call that ran out of time, the code TIMEOUT: the chain does not cross.
		wire := *op
		wire.Err, wire.Message, wire.Suggestions = nil, foldAdvice(op.Message, op.Suggestions), nil
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			wire.Code = "TIMEOUT"
		}
		s.failedReads.keep(failedRead{key: key, code: wire.Code, title: wire.Title, message: wire.Message})
		return resource.Value{}, &wire
	}
}

func checkedOutput(schema *sdkaction.Validator, value resource.Value) error {
	if schema == nil {
		return nil
	}
	err := resource.ValidateCompiledSchemaValue(schema, value)
	if err == nil {
		return nil
	}
	reason := err.Error()
	var op *resource.ResourceOperationError
	if errors.As(err, &op) {
		reason = op.Message
	}
	return &resource.ResourceOperationError{
		Err: err, Code: "INTERNAL", Title: "A fault of the plugin",
		Message: "The cluster was read, but the plugin made an answer that breaks its own format (" + reason + "). This is a fault of the plugin, not of the cluster: please report it with this text.",
	}
}
