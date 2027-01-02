package server_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	klebasev1 "github.com/fredcamps/klebase/gen/klebase/v1"
	"github.com/fredcamps/klebase/gen/klebase/v1/klebasev1connect"
	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/server"
	"github.com/fredcamps/klebase/internal/sim"
)

type client = klebasev1connect.KlebaseServiceClient

// start runs a server for an empty database on loopback, and returns its node, its disk and
// its URL.
func start(t *testing.T) (*node.Node, *sim.MemFS, string) {
	t.Helper()
	mem := sim.NewMemFS(1)
	log := slog.New(slog.DiscardHandler)
	n, err := node.Open(mem, sim.NewSeededRand(1), btree.Empty(), log)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(n, log)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("close the server: %v", err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
		if err := n.Close(); err != nil {
			t.Errorf("close the node: %v", err)
		}
	})
	return n, mem, "http://" + l.Addr().String()
}

// dial returns a client that uses only HTTP/1.1, or only HTTP/2 without TLS.
func dial(t *testing.T, url string, http2 bool, opts ...connecthttp.Option) client {
	t.Helper()
	var p http.Protocols
	p.SetHTTP1(!http2)
	p.SetUnencryptedHTTP2(http2)
	tr := &http.Transport{Protocols: &p}
	t.Cleanup(tr.CloseIdleConnections)
	return klebasev1connect.NewKlebaseServiceClient(
		connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: tr}, url, opts...)))
}

// startUsers is start with a store "users", at LSN 1.
func startUsers(t *testing.T) (*node.Node, *sim.MemFS, client) {
	t.Helper()
	n, mem, url := start(t)
	c := dial(t, url, false)
	if _, err := c.CreateStore(t.Context(), &klebasev1.CreateStoreRequest{Name: "users"}); err != nil {
		t.Fatal(err)
	}
	return n, mem, c
}

func put(key, value string) *klebasev1.Write {
	return &klebasev1.Write{Key: []byte(key), Op: &klebasev1.Write_Put{Put: []byte(value)}}
}

func del(key string) *klebasev1.Write {
	return &klebasev1.Write{Key: []byte(key), Op: &klebasev1.Write_Delete_{Delete: &klebasev1.Write_Delete{}}}
}

func mustExist(key string) *klebasev1.Condition {
	return &klebasev1.Condition{Key: []byte(key), Check: &klebasev1.Condition_MustExist{MustExist: &klebasev1.Condition_Exists{}}}
}

func mustNotExist(key string) *klebasev1.Condition {
	return &klebasev1.Condition{Key: []byte(key), Check: &klebasev1.Condition_MustNotExist{MustNotExist: &klebasev1.Condition_NotExists{}}}
}

func expected(key string, version uint64) *klebasev1.Condition {
	return &klebasev1.Condition{Key: []byte(key), Check: &klebasev1.Condition_ExpectedVersion{ExpectedVersion: version}}
}

func unmodified(key string, lsn uint64) *klebasev1.Condition {
	return &klebasev1.Condition{Key: []byte(key), Check: &klebasev1.Condition_UnmodifiedSince{UnmodifiedSince: lsn}}
}

// batch writes to the store "users" and returns the LSN.
func batch(ctx context.Context, c client, conds []*klebasev1.Condition, writes ...*klebasev1.Write) (uint64, error) {
	res, err := c.Batch(ctx, &klebasev1.BatchRequest{Store: "users", Conditions: conds, Writes: writes})
	return res.GetLsn(), err
}

func wantCode(t *testing.T, what string, err error, want connect.Code) {
	t.Helper()
	if err == nil || connect.CodeOf(err) != want {
		t.Errorf("%s: %v, want the code %v", what, err, want)
	}
}

// The three calls work over every protocol that the port serves (A1, A5).
func TestCalls(t *testing.T) {
	for name, tc := range map[string]struct {
		http2 bool
		opts  []connecthttp.Option
	}{
		"HTTP/1.1":      {false, nil},
		"h2c":           {true, nil},
		"gRPC over h2c": {true, []connecthttp.Option{connecthttp.WithGRPC()}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, url := start(t)
			c := dial(t, url, tc.http2, tc.opts...)
			for i, store := range []string{"users", "orders"} { // LSNs 1 and 2
				if _, err := c.CreateStore(t.Context(), &klebasev1.CreateStoreRequest{Name: store}); err != nil {
					t.Fatalf("create store %d: %v", i, err)
				}
			}
			for i, writes := range [][]*klebasev1.Write{
				{put("user:42", "Ana"), put("empty", "")}, // LSN 3
				{put("user:42", "Ana Silva")},
				{del("user:42")},
			} {
				if lsn, err := batch(t.Context(), c, nil, writes...); err != nil || lsn != uint64(i+3) {
					t.Fatalf("batch %d = %d, %v; want LSN %d", i, lsn, err, i+3)
				}
			}
			for _, tc := range []struct {
				store, key string
				readAt     *uint64
				value      string
				version    uint64
				readLSN    uint64
			}{
				{"users", "user:42", new(uint64(3)), "Ana", 3, 3},
				{"users", "user:42", new(uint64(4)), "Ana Silva", 4, 4},
				{"users", "user:42", new(uint64(0)), "", 0, 0},
				{"users", "user:42", nil, "", 0, 5}, // deleted
				{"users", "empty", nil, "", 3, 5},
				{"orders", "empty", nil, "", 0, 5},
			} {
				got, err := c.Get(t.Context(), &klebasev1.GetRequest{Store: tc.store, Key: []byte(tc.key), ReadAt: tc.readAt})
				if err != nil || string(got.GetValue()) != tc.value || got.GetVersion() != tc.version || got.GetReadLsn() != tc.readLSN {
					t.Errorf("get %s/%s = %v, %v; want %+v", tc.store, tc.key, got, err, tc)
				}
			}
		})
	}
}

// Each condition of a message is the right condition of the engine, and one that is false
// writes nothing.
func TestConditions(t *testing.T) {
	n, _, c := startUsers(t)
	if _, err := batch(t.Context(), c, nil, put("live", "1")); err != nil { // LSN 2
		t.Fatal(err)
	}
	if _, err := batch(t.Context(), c, nil, put("other", "1")); err != nil { // LSN 3
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ holds, fails *klebasev1.Condition }{
		"must exist":       {mustExist("live"), mustExist("missing")},
		"must not exist":   {mustNotExist("missing"), mustNotExist("live")},
		"expected version": {expected("live", 2), expected("live", 3)},
		"unmodified since": {unmodified("live", 3), unmodified("live", 1)},
	} {
		if _, err := batch(t.Context(), c, []*klebasev1.Condition{tc.holds}, put("x", "1")); err != nil {
			t.Errorf("%s: %v, want it to hold", name, err)
		}
		before := n.Snapshot().LSN()
		_, err := batch(t.Context(), c, []*klebasev1.Condition{tc.holds, tc.fails}, put("x", "2"))
		wantCode(t, name, err, connect.CodeAborted)
		if got := n.Snapshot().LSN(); got != before {
			t.Errorf("%s: LSN %d, want %d: an aborted batch was written", name, got, before)
		}
	}
}

// API spec test 3 (A2): a request at the limit works. One more is refused and writes nothing.
func TestLimits(t *testing.T) {
	n, _, c := startUsers(t)
	writes := func(count int) (all []*klebasev1.Write) {
		for i := range count {
			all = append(all, put(fmt.Sprint(i), ""))
		}
		return all
	}
	conds := func(count int) (all []*klebasev1.Condition) {
		for i := range count {
			all = append(all, mustNotExist(fmt.Sprintf("missing%d", i)))
		}
		return all
	}
	size := func(n int) string { return strings.Repeat("x", n) }
	for name, tc := range map[string]struct {
		limit int
		batch func(size int) *klebasev1.BatchRequest
		want  connect.Code
	}{
		"key": {1024, func(n int) *klebasev1.BatchRequest {
			return &klebasev1.BatchRequest{Writes: []*klebasev1.Write{put(size(n), "")}}
		}, connect.CodeInvalidArgument},
		"value": {1 << 20, func(n int) *klebasev1.BatchRequest {
			return &klebasev1.BatchRequest{Writes: []*klebasev1.Write{put("k", size(n))}}
		}, connect.CodeInvalidArgument},
		"writes": {1000, func(n int) *klebasev1.BatchRequest {
			return &klebasev1.BatchRequest{Writes: writes(n)}
		}, connect.CodeInvalidArgument},
		"conditions": {1000, func(n int) *klebasev1.BatchRequest {
			return &klebasev1.BatchRequest{Writes: writes(1), Conditions: conds(n)}
		}, connect.CodeInvalidArgument},
		"key of a condition": {1024, func(n int) *klebasev1.BatchRequest {
			return &klebasev1.BatchRequest{Writes: writes(1), Conditions: []*klebasev1.Condition{mustNotExist("c" + size(n-1))}}
		}, connect.CodeInvalidArgument},
		"message": {4 << 20, func(n int) *klebasev1.BatchRequest {
			req := &klebasev1.BatchRequest{Store: "users"}
			for _, key := range []string{"a", "b", "c"} {
				req.Writes = append(req.Writes, put(key, size(1<<20)))
			}
			req.Writes = append(req.Writes, put("d", size(1000)))
			last := req.Writes[3].Op.(*klebasev1.Write_Put)
			for proto.Size(req) != n {
				last.Put = []byte(size(len(last.Put) + n - proto.Size(req)))
			}
			return req
		}, connect.CodeResourceExhausted},
	} {
		req := tc.batch(tc.limit)
		req.Store = "users"
		if _, err := c.Batch(t.Context(), req); err != nil {
			t.Errorf("%s: at the limit: %v", name, err)
		}
		before := n.Snapshot().LSN()
		req = tc.batch(tc.limit + 1)
		req.Store = "users"
		_, err := c.Batch(t.Context(), req)
		wantCode(t, name+": over the limit", err, tc.want)
		if got := n.Snapshot().LSN(); got != before {
			t.Errorf("%s: LSN %d, want %d", name, got, before)
		}
	}
	get := func(key string) error {
		_, err := c.Get(t.Context(), &klebasev1.GetRequest{Store: "users", Key: []byte(key)})
		return err
	}
	if err := get(size(1024)); err != nil {
		t.Errorf("get at the limit: %v", err)
	}
	wantCode(t, "get over the limit", get(size(1025)), connect.CodeInvalidArgument)
	wantCode(t, "get of an empty key", get(""), connect.CodeInvalidArgument)
}

// Requests that can never work get a code that says so, and write nothing (E1).
func TestBadRequests(t *testing.T) {
	n, _, c := startUsers(t)
	before := n.Snapshot().LSN()
	one := []*klebasev1.Write{put("k", "v")}
	for name, tc := range map[string]struct {
		req  *klebasev1.BatchRequest
		want connect.Code
	}{
		"unknown store": {&klebasev1.BatchRequest{Store: "nope", Writes: one}, connect.CodeNotFound},
		"no store":      {&klebasev1.BatchRequest{Writes: one}, connect.CodeNotFound},
		"no writes":     {&klebasev1.BatchRequest{Store: "users"}, connect.CodeInvalidArgument},
		"empty key":     {&klebasev1.BatchRequest{Store: "users", Writes: []*klebasev1.Write{put("", "v")}}, connect.CodeInvalidArgument},
		"same key twice": {&klebasev1.BatchRequest{Store: "users", Writes: []*klebasev1.Write{put("k", "1"), del("k")}},
			connect.CodeInvalidArgument},
		"neither put nor delete": {&klebasev1.BatchRequest{Store: "users", Writes: []*klebasev1.Write{{Key: []byte("k")}}},
			connect.CodeInvalidArgument},
		"no check": {&klebasev1.BatchRequest{Store: "users", Writes: one, Conditions: []*klebasev1.Condition{{Key: []byte("k")}}},
			connect.CodeInvalidArgument},
		"condition from the future": {&klebasev1.BatchRequest{Store: "users", Writes: one,
			Conditions: []*klebasev1.Condition{unmodified("k", 99)}}, connect.CodeInvalidArgument},
	} {
		_, err := c.Batch(t.Context(), tc.req)
		wantCode(t, name, err, tc.want)
	}
	for name, want := range map[string]connect.Code{
		"users":                   connect.CodeAlreadyExists,
		"Not Valid":               connect.CodeInvalidArgument,
		strings.Repeat("x", 9999): connect.CodeInvalidArgument,
	} {
		_, err := c.CreateStore(t.Context(), &klebasev1.CreateStoreRequest{Name: name})
		wantCode(t, "create a store", err, want)
		if err != nil && len(err.Error()) > 1000 {
			t.Errorf("an error of %d bytes repeats the request", len(err.Error()))
		}
	}
	_, err := c.Get(t.Context(), &klebasev1.GetRequest{Store: "nope", Key: []byte("k")})
	wantCode(t, "get from an unknown store", err, connect.CodeNotFound)
	_, err = c.Get(t.Context(), &klebasev1.GetRequest{Store: "users", Key: []byte("k"), ReadAt: new(uint64(99))})
	wantCode(t, "get from the future", err, connect.CodeFailedPrecondition)
	if got := n.Snapshot().LSN(); got != before {
		t.Errorf("LSN %d, want %d: a bad request was written", got, before)
	}
}

// After a failed Sync, writes are UNAVAILABLE, without the details of the disk, and reads work.
func TestFailedDisk(t *testing.T) {
	_, mem, c := startUsers(t)
	if _, err := batch(t.Context(), c, nil, put("k", "v")); err != nil {
		t.Fatal(err)
	}
	mem.SetFaults(sim.FailNth(sim.OpSync, 1))
	for _, what := range []string{"the write that fails", "a later write"} {
		_, err := batch(t.Context(), c, nil, put("k", "new"))
		wantCode(t, what, err, connect.CodeUnavailable)
		if err != nil && strings.Contains(err.Error(), sim.ErrInjected.Error()) {
			t.Errorf("%s: %v tells the client about the disk", what, err)
		}
	}
	got, err := c.Get(t.Context(), &klebasev1.GetRequest{Store: "users", Key: []byte("k")})
	if err != nil || string(got.GetValue()) != "v" {
		t.Errorf("get = %v, %v; want v", got, err)
	}
}
