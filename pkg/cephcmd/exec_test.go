package cephcmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakeRunner struct {
	out   Output
	err   error
	block bool
	argv  []string
	lim   Limits
}

func (f *fakeRunner) Run(ctx context.Context, v Vector, l Limits) (Output, error) {
	argv := v.Words()
	f.argv, f.lim = argv, l
	if f.block {
		<-ctx.Done()
		return Output{}, fmt.Errorf("killed: %w", ctx.Err())
	}
	return f.out, f.err
}

func (f *fakeRunner) Close() error { return nil }

func TestClassify(t *testing.T) {
	cases := []struct {
		exit   int
		stderr string
		want   Kind
	}{
		{13, "Error EACCES: access denied: does your client key have mgr caps?", KindDenied},
		{1, "[errno 13] RADOS permission denied (error connecting to the cluster)", KindDenied},
		{1, "[errno 110] RADOS timed out (error connecting to the cluster)", KindUnavailable},
		// Without a key ceph never asks the monitors, so it says nothing about a quorum.
		{1, "auth: unable to find a keyring on /etc/ceph/ceph.client.x.keyring: (2) No such file or directory\n[errno 95] error connecting to the cluster", KindDenied},
		{1, "monclient: authenticate NOTE: no keyring found; disabled cephx authentication\n[errno 95] error connecting to the cluster", KindDenied},
		{110, "", KindUnavailable},
		{2, "Error ENOENT: unrecognized erasure code profile 'x'", KindNotFound},
		{22, "no valid command found; 10 closest matches:", KindUnsupported},
		{95, "Error EOPNOTSUPP: Module 'progress' is not enabled", KindUnsupported},
		{2, "Error ENOENT: Module not found", KindNotFound},
		{1, "Error EPERM: something", KindDenied},
		{11, "", KindUnavailable},
		{5, "weird", KindFailed},
		// What ceph --connect-timeout 15 prints without quorum (Tentacle 20.2.5, monitor stopped): exit 1 after 15 s.
		{1, "timed out\n", KindUnavailable},
		// Exit 1 or 13 alone is not a refusal: only the words of ceph are.
		{1, "", KindFailed},
		{1, "timeout: invalid option -- 'k'", KindFailed},
		{1, "Traceback (most recent call last):", KindFailed},
		{13, "", KindFailed},
		{126, "sh: 1: ceph: Permission denied", KindFailed},
		{1, "[errno 1] RADOS permission error (error connecting to the cluster)", KindDenied},
		{1, "monclient(hunting): handle_auth_bad_method server allowed_methods [2] but i only support [2]", KindDenied},
	}
	for _, c := range cases {
		if got := classify(c.exit, []byte(c.stderr)); got != c.want {
			t.Errorf("classify(%d, %q) = %v, want %v", c.exit, c.stderr, got, c.want)
		}
	}
}

func TestSanitizeRemovesSecrets(t *testing.T) {
	in := "\n  auth: key = AQBjb3JyZWN0aG9yc2ViYXR0ZXJ5c3RhcGxlMTIzNA== keyring=/etc/ceph/ceph.client.admin.keyring secret: hunter2\nsecond line"
	got := sanitize([]byte(in))
	for _, leak := range []string{"AQBjb3Jy", "ceph.client.admin.keyring", "hunter2", "second line"} {
		if strings.Contains(got, leak) {
			t.Errorf("sanitize kept %q: %q", leak, got)
		}
	}
	long := sanitize([]byte(strings.Repeat("é", 500)))
	if len(long) > maxDetail+len("…") {
		t.Errorf("not bounded: %d bytes", len(long))
	}
	if !strings.HasSuffix(long, "…") {
		t.Errorf("not marked as cut: %q", long[len(long)-8:])
	}
}

func TestExecErrors(t *testing.T) {
	ctx := context.Background()
	cmd := Status()

	r := &fakeRunner{err: fmt.Errorf("ssh: %w", ErrTransport)}
	_, _, err := Run(ctx, r, 0, cmd)
	if KindOf(err) != KindTransport || !errors.Is(err, ErrTransport) {
		t.Errorf("transport: %v", err)
	}
	if r.lim.MaxBytes != cmd.Spec().MaxBytes || r.lim.Timeout != cmd.Spec().Timeout {
		t.Errorf("limits not passed: %+v", r.lim)
	}

	r = &fakeRunner{err: ErrOutputTooLarge}
	if _, _, err = Run(ctx, r, 0, cmd); KindOf(err) != KindTooLarge {
		t.Errorf("too large: %v", err)
	}

	r = &fakeRunner{out: Output{Stdout: make([]byte, cmd.Spec().MaxBytes+1)}}
	if _, _, err = Run(ctx, r, 0, cmd); KindOf(err) != KindTooLarge {
		t.Errorf("runner ignored the limit, Exec must still refuse: %v", err)
	}

	r = &fakeRunner{out: Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}}
	_, _, err = Run(ctx, r, 0, cmd)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindDenied || e.ExitCode != 13 || e.Command != CmdStatus || !errors.Is(err, ErrDenied) {
		t.Errorf("denied: %#v", err)
	}

	if _, _, err = Run(ctx, r, Release(17), cmd); KindOf(err) != KindUnsupported {
		t.Errorf("old release: %v", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err = Run(cctx, &fakeRunner{}, 0, cmd); KindOf(err) != KindCanceled {
		t.Errorf("canceled: %v", err)
	}
}

func TestExecTimeout(t *testing.T) {
	saved := table
	table = append([]Spec(nil), table...)
	for i := range table {
		table[i].Timeout = 30 * time.Millisecond
	}
	defer func() { table = saved }()
	start := time.Now()
	_, _, err := Run(context.Background(), &fakeRunner{block: true}, 0, Status())
	if KindOf(err) != KindUnavailable || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("slow command: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("timeout took %v", d)
	}
	// The caller's own deadline is a cancellation, not a cluster fault.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	for i := range table {
		table[i].Timeout = time.Minute
	}
	if _, _, err := Run(ctx, &fakeRunner{block: true}, 0, Status()); KindOf(err) != KindCanceled {
		t.Fatalf("caller deadline: %v", err)
	}
}

// TestUnreachedNodeIsTransport: a runner that says the command never
// reached the node is a transport failure, also when the time limit ran out
// meanwhile; a command that ran out of time on the node is unavailable.
func TestUnreachedNodeIsTransport(t *testing.T) {
	ctx := context.Background()
	cmd := Status()
	r := &fakeRunner{err: fmt.Errorf("ssh: no answer from the node: %w: %w", ErrTransport, context.DeadlineExceeded)}
	if _, _, err := Run(ctx, r, 0, cmd); KindOf(err) != KindTransport {
		t.Errorf("unreached node: %v (%v)", err, KindOf(err))
	}
	r = &fakeRunner{err: fmt.Errorf("ssh: remote command: %w", context.DeadlineExceeded)}
	if _, _, err := Run(ctx, r, 0, cmd); KindOf(err) != KindUnavailable {
		t.Errorf("slow command: %v (%v)", err, KindOf(err))
	}
}

// TestTimeLimitIsMarked: a command that the time limit ended says so; a
// timeout that ceph itself reports does not.
func TestTimeLimitIsMarked(t *testing.T) {
	var e *Error
	_, _, err := Run(context.Background(), &fakeRunner{err: fmt.Errorf("runner: %w", context.DeadlineExceeded)}, 0, Status())
	if !errors.As(err, &e) || e.Kind != KindUnavailable || !e.TimeLimit {
		t.Errorf("time limit: %#v", err)
	}
	_, _, err = Run(context.Background(), &fakeRunner{out: Output{ExitCode: 1, Stderr: []byte("[errno 110] RADOS timed out (error connecting to the cluster)")}}, 0, Status())
	if !errors.As(err, &e) || e.Kind != KindUnavailable || e.TimeLimit {
		t.Errorf("ceph's own timeout: %#v", err)
	}
}
