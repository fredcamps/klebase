package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	klebasev1 "github.com/fredcamps/klebase/gen/klebase/v1"
	"github.com/fredcamps/klebase/gen/klebase/v1/klebasev1connect"
	"github.com/fredcamps/klebase/internal/catalog"
	"github.com/fredcamps/klebase/internal/mvcc"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/record"
	"github.com/fredcamps/klebase/internal/sequencer"
)

// The fixed limits of a request (API spec, A2). A batch inside them always fits in a log frame.
const (
	maxKeyLen     = 1 << 10
	maxValueLen   = 1 << 20
	maxWrites     = 1000
	maxConditions = 1000
	maxMessageLen = 4 << 20
)

// service answers the calls of klebase.v1. It checks limits and translates; every decision
// about a write is made by the node.
type service struct {
	node *node.Node
	log  *slog.Logger
}

// New returns a server for n that speaks HTTP/1.1, and HTTP/2 without TLS, on one port. The
// caller gives it a listener from Listen, and closes n after the server. Errors that no client
// can cause are reported to log.
func New(n *node.Node, log *slog.Logger) *http.Server {
	rpc := connect.NewServer()
	klebasev1connect.RegisterKlebaseServiceHandler(rpc, service{n, log})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, rpc, connecthttp.WithReadMaxBytes(maxMessageLen))
	srv := &http.Server{Handler: localOnly(mux), Protocols: new(http.Protocols)}
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	return srv
}

// CreateStore creates an empty store.
func (s service) CreateStore(ctx context.Context, req *klebasev1.CreateStoreRequest) (*klebasev1.CreateStoreResponse, error) {
	if _, err := s.node.CreateStore(ctx, req.GetName()); err != nil {
		return nil, s.rpcError(err)
	}
	return &klebasev1.CreateStoreResponse{}, nil
}

// Batch writes all of its writes, or none.
func (s service) Batch(ctx context.Context, req *klebasev1.BatchRequest) (*klebasev1.BatchResponse, error) {
	lsn, err := s.batch(ctx, req)
	if err != nil {
		return nil, s.rpcError(err)
	}
	return &klebasev1.BatchResponse{Lsn: lsn}, nil
}

func (s service) batch(ctx context.Context, req *klebasev1.BatchRequest) (lsn uint64, err error) {
	if len(req.GetWrites()) > maxWrites || len(req.GetConditions()) > maxConditions {
		return 0, invalid("%d writes and %d conditions, at most %d and %d are allowed",
			len(req.GetWrites()), len(req.GetConditions()), maxWrites, maxConditions)
	}
	snap := s.node.Snapshot()
	store, err := catalog.Lookup(ctx, snap, req.GetStore())
	snap.Release()
	if err != nil {
		return 0, err
	}
	var b record.Batch
	for i, w := range req.GetWrites() {
		op, err := toOp(store, w)
		if err != nil {
			return 0, fmt.Errorf("write %d: %w", i, err)
		}
		b.Ops = append(b.Ops, op)
	}
	var conds []sequencer.Condition
	for i, c := range req.GetConditions() {
		cond, err := toCondition(store, c)
		if err != nil {
			return 0, fmt.Errorf("condition %d: %w", i, err)
		}
		conds = append(conds, cond)
	}
	return s.node.Submit(ctx, b, conds...)
}

// Get reads one key. The name of the store and the value come from one snapshot (A1).
func (s service) Get(ctx context.Context, req *klebasev1.GetRequest) (*klebasev1.GetResponse, error) {
	snap := s.node.Snapshot()
	defer snap.Release()
	res, err := get(ctx, snap, req)
	if err != nil {
		return nil, s.rpcError(err)
	}
	return res, nil
}

func get(ctx context.Context, snap *mvcc.Snapshot, req *klebasev1.GetRequest) (*klebasev1.GetResponse, error) {
	if err := checkKey(req.GetKey()); err != nil {
		return nil, err
	}
	store, err := catalog.Lookup(ctx, snap, req.GetStore())
	if err != nil {
		return nil, err
	}
	at := snap.LSN()
	if req.ReadAt != nil {
		at = req.GetReadAt()
	}
	value, version, err := snap.Get(ctx, catalog.UserDB, store, req.GetKey(), at)
	if err != nil {
		return nil, err
	}
	// shortcut: value is used after Release, which is safe while the tree is in memory; copy it
	// when Release can free pages (M6).
	return &klebasev1.GetResponse{Value: value, Version: version, ReadLsn: at}, nil
}

func toOp(store uint32, w *klebasev1.Write) (record.Op, error) {
	op := record.Op{DBID: catalog.UserDB, StoreID: store, Key: w.GetKey()}
	switch w.GetOp().(type) {
	case *klebasev1.Write_Put:
		op.Type, op.Value = record.OpPut, w.GetPut()
	case *klebasev1.Write_Delete_:
		op.Type = record.OpDelete
	default:
		return op, invalid("neither put nor delete")
	}
	if len(op.Value) > maxValueLen {
		return op, invalid("value of %d bytes, at most %d are allowed", len(op.Value), maxValueLen)
	}
	return op, checkKey(op.Key)
}

func toCondition(store uint32, c *klebasev1.Condition) (sequencer.Condition, error) {
	cond := sequencer.Condition{DBID: catalog.UserDB, StoreID: store, Key: c.GetKey()}
	switch c.GetCheck().(type) {
	case *klebasev1.Condition_MustExist:
		cond.Check = sequencer.MustExist
	case *klebasev1.Condition_MustNotExist:
		cond.Check = sequencer.MustNotExist
	case *klebasev1.Condition_ExpectedVersion:
		cond.Check, cond.LSN = sequencer.ExpectedVersion, c.GetExpectedVersion()
	case *klebasev1.Condition_UnmodifiedSince:
		cond.Check, cond.LSN = sequencer.UnmodifiedSince, c.GetUnmodifiedSince()
	default:
		return cond, invalid("no check")
	}
	return cond, checkKey(cond.Key)
}

func checkKey(key []byte) error {
	if len(key) == 0 || len(key) > maxKeyLen {
		return invalid("key of %d bytes, want 1 to %d", len(key), maxKeyLen)
	}
	return nil
}
