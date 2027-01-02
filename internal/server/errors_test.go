package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/sequencer"
)

// Every engine error has its code (E1), also when it is wrapped or has another one as its cause.
// An error without a row is INTERNAL: it is logged, and the client gets no details.
func TestErrorCodes(t *testing.T) {
	secret := errors.New("open /data/wal: secret")
	for _, tc := range []struct {
		err    error
		want   connect.Code
		logged bool
	}{
		{sequencer.ErrAborted, connect.CodeAborted, false},
		{sequencer.ErrInvalid, connect.CodeInvalidArgument, false},
		{catalog.ErrName, connect.CodeInvalidArgument, false},
		{catalog.ErrNotFound, connect.CodeNotFound, false},
		{catalog.ErrExists, connect.CodeAlreadyExists, false},
		{mvcc.ErrTooOld, connect.CodeOutOfRange, false},
		{mvcc.ErrNotYet, connect.CodeFailedPrecondition, false},
		{context.Canceled, connect.CodeCanceled, false},
		{context.DeadlineExceeded, connect.CodeDeadlineExceeded, false},
		{fmt.Errorf("%w: %w", sequencer.ErrUnknown, secret), connect.CodeUnavailable, false},
		{fmt.Errorf("%w: %w", sequencer.ErrStopped, secret), connect.CodeUnavailable, false},
		{fmt.Errorf("%w: %w", sequencer.ErrUnknown, mvcc.ErrTooOld), connect.CodeUnavailable, false},
		{fmt.Errorf("%w: %w", mvcc.ErrCorrupt, secret), connect.CodeInternal, true},
		{secret, connect.CodeInternal, true},
	} {
		var out bytes.Buffer
		s := service{log: slog.New(slog.NewTextHandler(&out, nil))}
		got := s.rpcError(fmt.Errorf("wrapped: %w", tc.err))
		if got.Code() != tc.want || strings.Contains(got.Message(), "secret") || (out.Len() > 0) != tc.logged {
			t.Errorf("%v: code %v, message %q, logged %q", tc.err, got.Code(), got.Message(), out.String())
		}
	}
}
