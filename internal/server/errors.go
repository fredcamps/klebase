package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/sequencer"
)

// maxErrorLen limits the message of an error, because it can repeat a part of the request.
const maxErrorLen = 512

// codes is the table of API spec E1. The first match counts: the errors of a stopped node come
// first, because they can have any other error as their cause.
var codes = []struct {
	err  error
	code connect.Code
}{
	{sequencer.ErrUnknown, connect.CodeUnavailable},
	{sequencer.ErrStopped, connect.CodeUnavailable},
	{sequencer.ErrAborted, connect.CodeAborted},
	{sequencer.ErrInvalid, connect.CodeInvalidArgument},
	{catalog.ErrName, connect.CodeInvalidArgument},
	{catalog.ErrNotFound, connect.CodeNotFound},
	{catalog.ErrExists, connect.CodeAlreadyExists},
	{mvcc.ErrTooOld, connect.CodeOutOfRange},
	{mvcc.ErrNotYet, connect.CodeFailedPrecondition},
	{context.Canceled, connect.CodeCanceled},
	{context.DeadlineExceeded, connect.CodeDeadlineExceeded},
}

// rpcError returns what the client gets for err. Details about the disk stay here: the node
// reports why it stopped, and an error without a code is logged.
func (s service) rpcError(err error) *connect.Error {
	for _, c := range codes {
		if !errors.Is(err, c.err) {
			continue
		}
		msg := err.Error()
		if c.code == connect.CodeUnavailable {
			msg = c.err.Error()
		}
		if len(msg) > maxErrorLen {
			msg = strings.ToValidUTF8(msg[:maxErrorLen], "")
		}
		return connect.NewError(c.code, msg)
	}
	s.log.Error("request failed", "err", err)
	return connect.NewError(connect.CodeInternal, "internal error")
}

// invalid returns an error for a request that can never work.
func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", sequencer.ErrInvalid, fmt.Sprintf(format, args...))
}
