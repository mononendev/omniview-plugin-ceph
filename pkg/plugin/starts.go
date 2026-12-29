package plugin

import (
	"context"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"github.com/omniviewdev/plugin-sdk/pkg/types"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
)

// actionStartFailures answers why each connection that did not start did not, in the plugin's words. A host says a
// failed start in words of its own for some classes ("Access denied"), drops what is not one short sentence, and never
// carries a title or advice: the start page of the plugin reads the reason here.
const actionStartFailures = "start-failures"

// failedStart is the last failed start of a connection.
type failedStart struct {
	connection  string
	code        string
	title       string
	message     string
	suggestions []string
	class       string // the class of an SSH failure, else empty
	node        string // the node an SSH failure is about, else empty
	at          time.Time
}

// startFailures keeps the last failed start of each connection until one starts, and when each connection that runs
// started: one that started and then lost its cluster did not fail to start.
type startFailures struct {
	mu      sync.Mutex
	byID    map[string]failedStart
	running map[string]time.Time
}

func newStartFailures() *startFailures {
	return &startFailures{byID: map[string]failedStart{}, running: map[string]time.Time{}}
}

// started forgets the failure of a connection that started.
func (f *startFailures) started(id string) {
	f.mu.Lock()
	delete(f.byID, id)
	f.running[id] = time.Now().UTC()
	f.mu.Unlock()
}

// stopped says that a connection runs no longer.
func (f *startFailures) stopped(id string) {
	f.mu.Lock()
	delete(f.running, id)
	f.mu.Unlock()
}

// failed records why the start of connection id failed and returns the error that crosses the wire: the advice folded
// into the message, and a class whose words a host replaces by its own made a connection error, so that the window
// says the plugin's sentence. A cancelled start is no failure of the connection.
func (f *startFailures) failed(id string, err error) error {
	if err == nil {
		return nil
	}
	out := classifier{}.classify(err)
	var op *resource.ResourceOperationError
	if !errors.As(out, &op) {
		return out
	}
	record := failedStart{connection: id, code: op.Code, title: op.Title, message: op.Message, suggestions: slices.Clone(op.Suggestions), at: time.Now().UTC()}
	var ssh *sshaccess.Error
	if errors.As(err, &ssh) {
		record.class, record.node = string(ssh.Class), ssh.Node
	}
	f.mu.Lock()
	f.byID[id] = record
	delete(f.running, id)
	f.mu.Unlock()
	wire := *op
	wire.Message, wire.Suggestions = foldAdvice(op.Message, op.Suggestions), nil
	if hostWordsOnly(wire.Code) {
		wire.Code = "CONNECTION_ERROR"
	}
	return &wire
}

// hostWordsOnly are the classes whose title and sentence a host shows instead of the provider's (Omniview 0.37:
// apperror.ForResource).
func hostWordsOnly(code string) bool {
	switch code {
	case "FORBIDDEN", "PERMISSION_DENIED", "UNAUTHORIZED", "INTERNAL", "PROVIDER_ERROR", "CANCELLED":
		return true
	}
	return false
}

// value is the answer of the action: the failures, by connection id, and when each connection that runs started.
func (f *startFailures) value() (resource.Value, error) {
	f.mu.Lock()
	records := make([]failedStart, 0, len(f.byID))
	for _, r := range f.byID {
		records = append(records, r)
	}
	running := make(map[string]any, len(f.running))
	for id, at := range f.running {
		running[id] = at.Format(time.RFC3339)
	}
	f.mu.Unlock()
	sort.Slice(records, func(i, j int) bool { return records[i].connection < records[j].connection })
	out := make([]any, 0, len(records))
	for _, r := range records {
		suggestions := make([]any, len(r.suggestions))
		for i, s := range r.suggestions {
			suggestions[i] = s
		}
		out = append(out, map[string]any{
			"connection": r.connection, "code": r.code, "title": r.title, "message": r.message, "suggestions": suggestions,
			"class": r.class, "node": r.node, "at": r.at.Format(time.RFC3339),
		})
	}
	return resource.ValueFromNative(map[string]any{"failures": out, "started": running})
}

// startClient and startSession are the lifecycle's start callbacks: each failure is recorded for the start page.
func (p *provider) startClient(ctx context.Context, conn types.Connection) (*session, error) {
	s, err := p.createClient(ctx, conn)
	return s, p.starts.failed(conn.ID, err)
}

func (p *provider) startSession(ctx context.Context, conn types.Connection, s *session) error {
	if err := p.onStart(ctx, conn, s); err != nil {
		return p.starts.failed(conn.ID, err)
	}
	p.starts.started(conn.ID)
	return nil
}
