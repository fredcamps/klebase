package client_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/server"
	"github.com/fredcamps/klebase/internal/sim"
	"github.com/fredcamps/klebase/pkg/client"
)

// open returns a session on a server with an empty database, over a real connection, and a
// function that returns the newest LSN.
func open(t *testing.T) (*client.Session, func() uint64) {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	n, err := node.Open(sim.NewMemFS(1), sim.NewSeededRand(1), btree.Empty(), log)
	if err != nil {
		t.Fatal(err)
	}
	l, err := server.Listen("localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(n, log)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(l) }()
	conn, err := client.Dial(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(conn.Close(), srv.Close(), n.Close()); err != nil {
			t.Error(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("serve: %v", err)
		}
	})
	return conn.Session(), func() uint64 {
		snap := n.Snapshot()
		defer snap.Release()
		return snap.LSN()
	}
}

// API spec test 1 (A1, A3, A5): Get returns the value and the version that the write returned.
func TestWriteAndRead(t *testing.T) {
	s, _ := open(t)
	for _, name := range []string{"users", "orders"} {
		if err := s.CreateStore(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	users, orders := s.Store("users"), s.Store("orders")
	key := []byte("user:42")
	for _, tc := range []struct {
		name  string
		store *client.Store
		write func(context.Context, []byte, []byte) (uint64, error)
		value string
	}{
		{"put", users, users.Put, "Ana"},
		{"put again", users, users.Put, "Ana Maria"},
		{"update", users, users.Update, "Ana Silva"},
		{"put an empty value", users, users.Put, ""},
		{"update an empty value", users, users.Update, "Ana"},
		{"another store", orders, orders.Put, "book"},
	} {
		version, err := tc.write(t.Context(), key, []byte(tc.value))
		if err != nil || version == 0 {
			t.Fatalf("%s: version %d, %v", tc.name, version, err)
		}
		got, err := tc.store.Get(t.Context(), key)
		if err != nil || string(got.Value) != tc.value || got.Version != version {
			t.Errorf("%s: get = %q version %d, %v; want %q version %d",
				tc.name, got.Value, got.Version, err, tc.value, version)
		}
	}
	if got, err := users.Get(t.Context(), key); err != nil || string(got.Value) != "Ana" {
		t.Errorf("users after a write to orders = %q, %v; want Ana", got.Value, err)
	}
}

// API spec test 2 (A3, A4): each expected failure has its own error, and writes nothing.
func TestErrors(t *testing.T) {
	s, lsn := open(t)
	if err := s.CreateStore(t.Context(), "users"); err != nil {
		t.Fatal(err)
	}
	before, k := lsn(), []byte("k")
	users, nope := s.Store("users"), s.Store("nope")
	create := func(name string) error { return s.CreateStore(t.Context(), name) }
	get := func(s *client.Store) error { _, err := s.Get(t.Context(), k); return err }
	put := func(s *client.Store, key []byte) error { _, err := s.Put(t.Context(), key, k); return err }
	update := func(s *client.Store) error { _, err := s.Update(t.Context(), k, k); return err }
	all := []error{client.ErrKeyNotFound, client.ErrStoreNotFound, client.ErrStoreExists}
	for _, tc := range []struct {
		name string
		err  error
		want error // nil for an error without a name
		text string
	}{
		{"update a missing key", update(users), client.ErrKeyNotFound, ""},
		{"get a missing key", get(users), client.ErrKeyNotFound, ""},
		{"put, no store", put(nope, k), client.ErrStoreNotFound, ""},
		{"update, no store", update(nope), client.ErrStoreNotFound, ""},
		{"get, no store", get(nope), client.ErrStoreNotFound, ""},
		{"create a store twice", create("users"), client.ErrStoreExists, ""},
		{"empty key", put(users, nil), nil, "key of 0 bytes"},
		{"bad name", create("A B"), nil, "name"},
	} {
		if tc.err == nil || !strings.Contains(tc.err.Error(), tc.text) {
			t.Errorf("%s: %v, want an error with %q", tc.name, tc.err, tc.text)
		}
		for _, e := range all {
			if errors.Is(tc.err, e) != (e == tc.want) {
				t.Errorf("%s: %v, want the error %v", tc.name, tc.err, tc.want)
			}
		}
	}
	if got := lsn(); got != before {
		t.Errorf("LSN %d, want %d: a failed call was written", got, before)
	}
}

// A call ends when its context ends, and the error says so.
func TestContext(t *testing.T) {
	s, _ := open(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Store("users").Get(ctx, []byte("k")); !errors.Is(err, context.Canceled) {
		t.Errorf("get: %v, want context.Canceled", err)
	}
}

// All calls use one HTTP/2 connection. Close closes it, also while a call is running, and later
// calls fail.
func TestClose(t *testing.T) {
	opened, closed := make(chan struct{}, 9), make(chan struct{}, 9)
	running := make(chan struct{})
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 3 {
			http.NotFound(w, r)
			return
		}
		close(running)
		<-r.Context().Done()
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened <- struct{}{}
		case http.StateClosed:
			closed <- struct{}{}
		}
	}
	srv.Start()
	defer srv.Close()
	conn, err := client.Dial(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	get := func() error {
		_, err := conn.Session().Store("users").Get(t.Context(), []byte("k"))
		return err
	}
	for range 3 {
		if err := get(); err == nil {
			t.Error("get from another server worked")
		}
	}
	failed := make(chan error, 1)
	go func() { failed <- get() }()
	<-running
	if len(opened) != 1 || len(closed) != 0 {
		t.Errorf("%d connections opened and %d closed, want 1 and 0", len(opened), len(closed))
	}
	if err := errors.Join(conn.Close(), conn.Close()); err != nil {
		t.Errorf("close twice: %v", err)
	}
	if err := <-failed; err == nil {
		t.Error("the running call worked")
	}
	<-closed
	if err := get(); err == nil || calls.Load() != 4 {
		t.Errorf("get after Close: %v, %d calls; want an error and 4 calls", err, calls.Load())
	}
}

// Close works right after an answer.
func TestCloseAfterCall(t *testing.T) {
	for range 50 {
		closed := make(chan struct{}, 9)
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.Config.Protocols = new(http.Protocols)
		srv.Config.Protocols.SetUnencryptedHTTP2(true)
		srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				closed <- struct{}{}
			}
		}
		srv.Start()
		conn, err := client.Dial(srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Session().Store("users").Get(t.Context(), []byte("k")); err == nil {
			t.Error("get from another server worked")
		}
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("the connection is open after Close")
		}
		srv.Close()
	}
}

// Dial checks only the form of the address. The first call finds out if the server is there.
func TestDial(t *testing.T) {
	for addr, want := range map[string]bool{
		"localhost:1": true, "[::1]:1": true, "db.example:7070": true,
		"": false, "localhost": false, ":7070": false, "localhost:": false,
		"http://localhost:7070": false, "localhost:7070/path": false, "user@localhost:7070": false,
	} {
		conn, err := client.Dial(addr)
		if (err == nil) != want {
			t.Errorf("dial %q: %v, want it to work: %v", addr, err, want)
		}
		if err == nil {
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
		}
	}
	conn, err := client.Dial("localhost:1") // nothing listens there
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Session().Store("users").Get(t.Context(), []byte("k")); err == nil {
		t.Error("get without a server worked")
	}
}
