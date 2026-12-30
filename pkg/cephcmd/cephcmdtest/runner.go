// Package cephcmdtest serves recorded command output to code under test and
// names fixture files. It is for tests and the developer record tool only.
package cephcmdtest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// Resolve finds the table entry of an argument vector and returns it with
// the parameters between the prefix and "--format json".
func Resolve(argv []string) (cephcmd.Spec, []string, error) {
	if len(argv) < 2 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return cephcmd.Spec{}, nil, errors.New("cephcmdtest: argv does not end with --format json")
	}
	body := argv[:len(argv)-2]
	if len(body) >= 2 && body[0] == "--connect-timeout" {
		body = body[2:]
	}
	var best cephcmd.Spec
	var bestWords []string
	for _, s := range cephcmd.Table() {
		words := append(slices.Clone(s.Prefix), s.Args...)
		if len(words) <= len(body) && slices.Equal(words, body[:len(words)]) && len(words) > len(bestWords) {
			best, bestWords = s, words
		}
	}
	if best.Name == "" {
		return cephcmd.Spec{}, nil, fmt.Errorf("cephcmdtest: argv %q is not in the table", strings.Join(body, " "))
	}
	return best, body[len(bestWords):], nil
}

// FileName is the fixture file of a command: the prefix joined by "_",
// plus the profile name for `osd erasure-code-profile get`; `pg ls` with
// its list of states is pg_ls.json. Other parameters do not change the file.
func FileName(spec cephcmd.Spec, params []string) string {
	name := strings.ReplaceAll(string(spec.Name), " ", "_")
	if spec.Name == cephcmd.CmdPGLsNotClean {
		name = "pg_ls"
	}
	if spec.Name == cephcmd.CmdECProfileGet && len(params) == 1 {
		name += "." + params[0]
	}
	return name + ".json"
}

// Meta is record.json: how the fixtures were recorded.
type Meta struct {
	Release string `json:"release"`
	Version string `json:"version"`
	// Exit maps a fixture file to a non-zero exit code it was recorded with.
	Exit map[string]int `json:"exit,omitempty"`
	// Errors maps a command to the kind of error it failed with.
	Errors map[string]string `json:"errors,omitempty"`
}

// Hook can replace the answer of a call. It returns handled=false to fall
// through to the fixture.
type Hook func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (out cephcmd.Output, err error, handled bool)

// Runner serves fixture files of one directory.
type Runner struct {
	Dir  string
	Hook Hook

	mu      sync.Mutex
	calls   []cephcmd.Name
	files   map[string][]byte
	exit    map[string]int
	active  atomic.Int32
	overlap atomic.Bool
	closed  atomic.Bool
}

// NewRunner reads every file of dir.
func NewRunner(dir string) (*Runner, error) {
	r := &Runner{Dir: dir, files: map[string][]byte{}, exit: map[string]int{}}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		if e.Name() == "record.json" {
			var m Meta
			if err := json.Unmarshal(b, &m); err != nil {
				return nil, err
			}
			for k, v := range m.Exit {
				r.exit[k] = v
			}
			continue
		}
		r.files[e.Name()] = b
	}
	return r, nil
}

// NewMemRunner serves the given files (fixture file name to content).
func NewMemRunner(files map[string][]byte) *Runner {
	r := &Runner{files: map[string][]byte{}, exit: map[string]int{}}
	for k, v := range files {
		r.files[k] = v
	}
	return r
}

// SetHook replaces Hook while commands may run.
func (r *Runner) SetHook(h Hook) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Hook = h
}

// Set replaces the content of a fixture file.
func (r *Runner) Set(file string, data []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[file] = data
}

// File returns the content of a fixture file.
func (r *Runner) File(file string) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.files[file]
}

// Calls returns the commands run so far and resets the list.
func (r *Runner) Calls() []cephcmd.Name {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.calls
	r.calls = nil
	return c
}

// Overlapped reports whether two Run calls ever ran at the same time.
func (r *Runner) Overlapped() bool { return r.overlap.Load() }

// Closed reports whether Close was called.
func (r *Runner) Closed() bool { return r.closed.Load() }

// Run implements cephcmd.Runner.
func (r *Runner) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	if r.active.Add(1) > 1 {
		r.overlap.Store(true)
	}
	defer r.active.Add(-1)
	spec, params, err := Resolve(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	r.mu.Lock()
	r.calls = append(r.calls, spec.Name)
	n := 0
	for _, c := range r.calls {
		if c == spec.Name {
			n++
		}
	}
	hook := r.Hook
	r.mu.Unlock()
	if hook != nil {
		if out, err, ok := hook(ctx, spec, params, n); ok {
			return out, err
		}
	}
	file := FileName(spec, params)
	r.mu.Lock()
	b, ok := r.files[file]
	exit := r.exit[file]
	r.mu.Unlock()
	if !ok {
		return cephcmd.Output{ExitCode: 2, Stderr: []byte("Error ENOENT: no fixture " + file)}, nil
	}
	if limits.MaxBytes > 0 && int64(len(b)) > limits.MaxBytes {
		return cephcmd.Output{}, cephcmd.ErrOutputTooLarge
	}
	return cephcmd.Output{Stdout: slices.Clone(b), ExitCode: exit}, nil
}

// Close implements cephcmd.Runner.
func (r *Runner) Close() error {
	r.closed.Store(true)
	return nil
}
