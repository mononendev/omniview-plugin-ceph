package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"go.yaml.in/yaml/v3"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
)

// The accepted risks of a cluster are in a file of the plugin's own, one for each cluster by its fsid:
// ~/.config/omniview-ceph/accepted/<fsid>.yaml. A connection's name can change and two names can reach one cluster;
// the fsid stays. The file is YAML that a person can read, edit or remove. It survives updates of the plugin and
// restarts, and the plugin never writes to the cluster files or to the Proxmox VE plugin's file.
//
// A file that cannot be read accepts nothing, and the overview says why. A file that changed is read once it has been
// left alone for acceptedSettle, so that the checks do not flap while a person saves it.

// DefaultAcceptedDir is where the files of accepted risks are.
const DefaultAcceptedDir = "~/.config/omniview-ceph/accepted"

// acceptedSettle is how long a changed file waits before it is read.
const acceptedSettle = 2 * time.Second

// maxAcceptedBytes bounds a file: the plugin writes a few kilobytes.
const maxAcceptedBytes = 1 << 20

// reFSID is the form of an fsid: a UUID, and so a safe file name.
var reFSID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const acceptedHeader = `# Risks of the design of the Ceph cluster with this fsid, accepted in the Ceph plugin of Omniview.
# While a risk is not worse than on the day it was accepted, the plugin does not show it as a warning and its check
# is clear; a fault of now is never hidden. Remove an entry, or this file, to stop accepting. A file that cannot be
# read accepts nothing. Nothing here changes the cluster.
`

// acceptedDoc is the content of a file.
type acceptedDoc struct {
	FSID     string                `yaml:"fsid"`
	Accepted []analysis.Acceptance `yaml:"accepted"`
}

// acceptedState is what the file of one cluster says now.
type acceptedState struct {
	list    []analysis.Acceptance
	problem string // why it accepts nothing
	path    string
	gen     uint64 // changes when list or problem does
}

type fileStamp struct {
	exists bool
	mod    time.Time
	size   int64
}

type acceptedFile struct {
	acceptedState
	stamp fileStamp
}

// acceptedStore keeps the files of accepted risks.
type acceptedStore struct {
	dir string
	now func() time.Time

	mu    sync.Mutex
	files map[string]*acceptedFile
}

// acceptedGens numbers the states of the files, across stores: a cache keyed by one never mistakes another for it.
var acceptedGens atomic.Uint64

func newAcceptedStore(dir string) *acceptedStore {
	if dir == "" {
		dir = DefaultAcceptedDir
	}
	return &acceptedStore{dir: dir, now: time.Now, files: map[string]*acceptedFile{}}
}

func (s *acceptedStore) path(fsid string) (string, error) {
	if !reFSID.MatchString(fsid) {
		return "", fmt.Errorf("the cluster's fsid %q is not a UUID", fsid)
	}
	dir := s.dir
	if rest, ok := cutHome(dir); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, rest)
	}
	return filepath.Join(dir, fsid+".yaml"), nil
}

func cutHome(p string) (string, bool) {
	if p == "~" {
		return "", true
	}
	if len(p) > 1 && p[0] == '~' && p[1] == '/' {
		return p[2:], true
	}
	return "", false
}

func stampOf(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileStamp{}, nil
	}
	if err != nil {
		return fileStamp{}, err
	}
	if !info.Mode().IsRegular() {
		return fileStamp{}, errors.New("it is not a file")
	}
	return fileStamp{exists: true, mod: info.ModTime(), size: info.Size()}, nil
}

// parseAccepted reads the content of the file of fsid.
func parseAccepted(raw []byte, fsid string) ([]analysis.Acceptance, error) {
	var doc acceptedDoc
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) { // only comments, or nothing
			return nil, nil
		}
		return nil, err
	}
	if doc.FSID != fsid {
		return nil, fmt.Errorf("it is of fsid %q, not of this cluster", doc.FSID)
	}
	keys := map[string]bool{}
	for i, a := range doc.Accepted {
		if err := a.Validate(); err != nil {
			return nil, fmt.Errorf("entry %d: %w", i+1, err)
		}
		if keys[a.Key()] {
			return nil, fmt.Errorf("entry %d: %s is accepted twice", i+1, a.Key())
		}
		keys[a.Key()] = true
	}
	return doc.Accepted, nil
}

// state is what the file of fsid says now. The file is read again when it changed and has been left alone since.
func (s *acceptedStore) state(fsid string) acceptedState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateLocked(fsid, false)
}

func (s *acceptedStore) stateLocked(fsid string, now bool) acceptedState {
	path, err := s.path(fsid)
	if err != nil {
		return acceptedState{problem: err.Error()}
	}
	f := s.files[fsid]
	stamp, statErr := stampOf(path)
	if f != nil && statErr == nil && stamp == f.stamp {
		return f.acceptedState
	}
	// A file being written: what was read before holds until it has been left alone.
	if f != nil && statErr == nil && !now && stamp.exists && s.now().Sub(stamp.mod).Abs() < acceptedSettle {
		return f.acceptedState
	}
	next := acceptedState{path: path}
	switch {
	case statErr != nil:
		next.problem = "The file of accepted risks " + path + " cannot be read (" + statErr.Error() + "): nothing is accepted."
	case stamp.exists:
		var raw []byte
		err := errors.New("it is larger than 1 MiB")
		if stamp.size <= maxAcceptedBytes {
			raw, err = os.ReadFile(path)
		}
		if err == nil {
			next.list, err = parseAccepted(raw, fsid)
		}
		if err != nil {
			next.list, next.problem = nil, "The file of accepted risks "+path+" cannot be read ("+err.Error()+"): nothing is accepted. Correct it, or remove it to accept nothing."
		}
	}
	if f == nil || !reflect.DeepEqual(f.list, next.list) || f.problem != next.problem {
		next.gen = acceptedGens.Add(1)
	} else {
		next.gen = f.gen
	}
	s.files[fsid] = &acceptedFile{acceptedState: next, stamp: stamp}
	return next
}

// update changes the acceptances of fsid and writes the file at once, as a whole: a reader sees the old file or the
// new one. A file that cannot be read is not overwritten.
func (s *acceptedStore) update(fsid string, change func([]analysis.Acceptance) ([]analysis.Acceptance, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stateLocked(fsid, true)
	if st.problem != "" {
		return &resource.ResourceOperationError{Code: "CONFLICT", Title: "The file of accepted risks cannot be read", Message: st.problem + " Nothing was changed."}
	}
	list, err := change(slices.Clone(st.list))
	if err != nil {
		return err
	}
	raw, err := yaml.Marshal(acceptedDoc{FSID: fsid, Accepted: list})
	if err != nil {
		return err
	}
	if err := writeWhole(st.path, append([]byte(acceptedHeader), raw...)); err != nil {
		return &resource.ResourceOperationError{Code: "INTERNAL", Title: "The file of accepted risks was not written", Message: err.Error()}
	}
	stamp, err := stampOf(st.path)
	if err != nil {
		return err
	}
	s.files[fsid] = &acceptedFile{acceptedState: acceptedState{list: list, path: st.path, gen: acceptedGens.Add(1)}, stamp: stamp}
	return nil
}

// writeWhole replaces the file by a new one with data, readable by its owner alone.
func writeWhole(path string, data []byte) error {
	// A link stays a link: what it names is replaced.
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".accepted-*.yaml")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// The actions of the accepted risks. They are for people only, hidden from menus and from agents: an agent reads what
// is accepted in next_actions and accepts nothing. They are actions of the cluster record, because a page of a
// connection runs a write on a record.
const (
	actionAcceptRisk      = "accept-risk"
	actionStopAccepting   = "stop-accepting"
	actionConfirmAccepted = "confirm-accepted"
)

func acceptDescriptors() []sdkaction.Descriptor {
	write := func(id, label, icon, description string, params *sdkaction.Schema) sdkaction.Descriptor {
		return sdkaction.Descriptor{ID: id, Label: label, Icon: icon, Hidden: true, Scope: sdkaction.ScopeInstance, Effect: sdkaction.EffectWrite,
			Description: description, ParamsSchema: params, Presentation: notForAgents()}
	}
	key := &sdkaction.Schema{
		Properties:           map[string]sdkaction.SchemaProperty{"key": {Type: sdkaction.SchemaString, Description: "The key of the acceptance, as next_actions lists it.", MinLength: new(uint64(1))}},
		Required:             []string{"key"},
		AdditionalProperties: new(false),
	}
	return []sdkaction.Descriptor{
		write(actionAcceptRisk, "Accept a risk of the design", "shield-check",
			"Accept a risk of the design of this cluster, as it is today, in the plugin's file of accepted risks. The risk then leaves the next actions and its check is clear until it becomes worse. Nothing in the cluster changes.",
			&sdkaction.Schema{
				Properties: map[string]sdkaction.SchemaProperty{
					"risk":  {Type: sdkaction.SchemaString, Description: "The id of the next action of the risk.", MinLength: new(uint64(1))},
					"scope": {Type: sdkaction.SchemaString, Enum: []string{analysis.ScopeRisk, analysis.ScopeRule, analysis.ScopeAll}, Description: "This risk, its rule, or every rule of its failure domain."},
					"note":  {Type: sdkaction.SchemaString, Description: "Why, in the person's words."},
				},
				Required:             []string{"risk", "scope"},
				AdditionalProperties: new(false),
			}),
		write(actionStopAccepting, "Stop accepting a risk", "shield-off", "Remove an acceptance from the plugin's file of accepted risks: what it hid is shown again.", key),
		write(actionConfirmAccepted, "Confirm the new pools of an acceptance", "check",
			"Add the pools that a rule-wide or cluster-wide acceptance covers since its day to it, as they are now.", key),
	}
}

// acceptedView is the answer of the actions of the accepted risks.
type acceptedView struct {
	Key      string `json:"key"`
	Sentence string `json:"sentence"`
	File     string `json:"file"`
}

func (p *provider) runClusterAction(ctx context.Context, s *session, req resource.ActionRequest) (resource.Value, error) {
	params, err := parameters(req.Input, "risk", "scope", "note", "key")
	if err != nil {
		return resource.Value{}, err
	}
	snap, rep, err := s.report(ctx)
	if err != nil {
		return resource.Value{}, err
	}
	if req.Reference.Address.ID != rep.FSID {
		return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This connection reaches another cluster than the record names."}
	}
	var answerKey, sentence string
	switch req.Action {
	case actionAcceptRisk:
		risk, err := textParam(params, "risk", true, maxNameBytes)
		if err != nil {
			return resource.Value{}, err
		}
		scope, err := textParam(params, "scope", true, 16)
		if err != nil {
			return resource.Value{}, err
		}
		note, err := textParam(params, "note", false, analysis.MaxNoteBytes)
		if err != nil {
			return resource.Value{}, err
		}
		a, err := analysis.NewAcceptance(snap, rep.Survival, rep.Risks, risk, scope, note, time.Now())
		switch {
		case errors.Is(err, analysis.ErrNoRisk):
			return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found",
				Message: "This risk is not in the newest analysis of the cluster: it may have changed. Read the next actions again."}
		case err != nil:
			return resource.Value{}, invalidInput("", err.Error())
		}
		err = p.accepted.update(rep.FSID, func(list []analysis.Acceptance) ([]analysis.Acceptance, error) {
			list = slices.DeleteFunc(list, func(b analysis.Acceptance) bool { return b.Key() == a.Key() })
			return append(list, a), nil
		})
		if err != nil {
			return resource.Value{}, err
		}
		answerKey, sentence = a.Key(), a.Sentence()
	case actionStopAccepting, actionConfirmAccepted:
		key, err := textParam(params, "key", true, 1024)
		if err != nil {
			return resource.Value{}, err
		}
		err = p.accepted.update(rep.FSID, func(list []analysis.Acceptance) ([]analysis.Acceptance, error) {
			i := slices.IndexFunc(list, func(b analysis.Acceptance) bool { return b.Key() == key })
			if i < 0 {
				return nil, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "Nothing is accepted under this key: the file may have changed."}
			}
			sentence = list[i].Sentence()
			if req.Action == actionStopAccepting {
				return slices.Delete(list, i, i+1), nil
			}
			list[i] = analysis.WithNewPools(snap, rep.Survival, list[i])
			return list, nil
		})
		if err != nil {
			return resource.Value{}, err
		}
		answerKey = key
	default:
		return resource.Value{}, resource.NewError("UNSUPPORTED", "The plugin has no action "+req.Action+".")
	}
	// The facts and the records follow at once, not with the next read of the cluster.
	s.touch()
	return answer(acceptedView{Key: answerKey, Sentence: sentence, File: p.accepted.state(rep.FSID).path})
}
