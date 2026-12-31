package cephcmd

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// A command whose time ran out while the broker is uploaded is a time limit with the words of the busy link, never a
// transport failure: the connection is not lost, bytes arrive.
func TestATimeLimitDuringAnUploadIsNoTransportFailure(t *testing.T) {
	t.Parallel()
	spec, _ := Lookup(CmdOSDDump)
	ctx := context.Background()
	_, err := settle(ctx, ctx, spec, Output{}, fmt.Errorf("%w: %w", ErrUploading, context.DeadlineExceeded))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUnavailable || !e.TimeLimit || KindOf(err) == KindTransport || !errors.Is(err, ErrUploading) {
		t.Fatalf("%+v", err)
	}
}
