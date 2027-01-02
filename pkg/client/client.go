package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	klebasev1 "github.com/fredcamps/klebase/gen/klebase/v1"
	"github.com/fredcamps/klebase/gen/klebase/v1/klebasev1connect"
)

// Errors that a program can expect. Compare with errors.Is.
var (
	ErrKeyNotFound   = errors.New("key not found")
	ErrStoreNotFound = errors.New("store not found")
	ErrStoreExists   = errors.New("store already exists")
)

// Conn is a connection to one node. It is safe for concurrent use. A program needs only one.
type Conn struct {
	rpc klebasev1connect.KlebaseServiceClient

	mu   sync.Mutex
	open map[*netConn]struct{} // the open network connections; nil after Close
}

// Dial returns a connection to the node at addr, a host and a port. It does not contact the
// node: if nobody is there, the first call returns the error.
func Dial(addr string) (*Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("client: dial: %w", err)
	}
	if u, err := url.Parse("http://" + addr); err != nil || host == "" || port == "" || u.Host != addr {
		return nil, fmt.Errorf("client: dial: address %q, want host:port", addr)
	}
	c := &Conn{open: map[*netConn]struct{}{}}
	// HTTP/2 without TLS: all calls share one TCP connection.
	t := &http.Transport{DialContext: c.dial, Protocols: new(http.Protocols)}
	t.Protocols.SetUnencryptedHTTP2(true)
	c.rpc = klebasev1connect.NewKlebaseServiceClient(
		connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: t}, "http://"+addr)))
	return c, nil
}

// Close closes the network connection. Running calls fail, and so do later ones.
func (c *Conn) Close() error {
	c.mu.Lock()
	open := c.open
	c.open = nil
	c.mu.Unlock()
	var errs []error
	for n := range open {
		if err := n.Conn.Close(); !errors.Is(err, net.ErrClosed) { // the transport can be faster
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dial opens a network connection that Close can find. http.Transport.CloseIdleConnections is
// not enough: just after an answer, a connection can still count as busy, and would stay open.
func (c *Conn) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := new(net.Dialer).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		return nil, errors.Join(net.ErrClosed, conn.Close())
	}
	n := &netConn{conn, c}
	c.open[n] = struct{}{}
	return n, nil
}

// netConn is a network connection that leaves Conn.open when it closes.
type netConn struct {
	net.Conn
	owner *Conn
}

func (n *netConn) Close() error {
	n.owner.mu.Lock()
	delete(n.owner.open, n)
	n.owner.mu.Unlock()
	return n.Conn.Close()
}

// Session returns a session, which creates and opens stores. It is safe for concurrent use.
func (c *Conn) Session() *Session { return &Session{c.rpc} }

// Session creates and opens stores. From M4b on, it belongs to one user.
type Session struct {
	rpc klebasev1connect.KlebaseServiceClient
}

// Record is a value and its version, the LSN of the write that saved it.
type Record struct {
	Value   []byte
	Version uint64
}

// CreateStore creates an empty store. If the name is used, it returns ErrStoreExists.
func (s *Session) CreateStore(ctx context.Context, name string) error {
	_, err := s.rpc.CreateStore(ctx, &klebasev1.CreateStoreRequest{Name: name})
	return wrap("create store", err)
}

// Store returns the store with this name. It does not contact the node: if the store does not
// exist, every call on it returns ErrStoreNotFound. It is safe for concurrent use.
func (s *Session) Store(name string) *Store { return &Store{s.rpc, name} }

// Store reads and writes the data of one store.
type Store struct {
	rpc  klebasev1connect.KlebaseServiceClient
	name string
}

// Get returns the newest value of key. If there is none, it returns ErrKeyNotFound.
func (s *Store) Get(ctx context.Context, key []byte) (Record, error) {
	res, err := s.rpc.Get(ctx, &klebasev1.GetRequest{Store: s.name, Key: key})
	if err != nil {
		return Record{}, wrap("get", err)
	}
	if res.GetVersion() == 0 {
		return Record{}, wrap("get", ErrKeyNotFound)
	}
	return Record{Value: res.GetValue(), Version: res.GetVersion()}, nil
}

// Put saves value, also if key has one already, and returns its version.
func (s *Store) Put(ctx context.Context, key, value []byte) (version uint64, err error) {
	version, err = s.batch(ctx, put(key, value))
	return version, wrap("put", err)
}

// Update replaces the value of key and returns the new version. If key has no value, it saves
// nothing and returns ErrKeyNotFound.
func (s *Store) Update(ctx context.Context, key, value []byte) (version uint64, err error) {
	version, err = s.batch(ctx, put(key, value), &klebasev1.Condition{
		Key: key, Check: &klebasev1.Condition_MustExist{MustExist: &klebasev1.Condition_Exists{}},
	})
	if connect.CodeOf(err) == connect.CodeAborted { // the only condition is false
		err = ErrKeyNotFound
	}
	return version, wrap("update", err)
}

func (s *Store) batch(
	ctx context.Context, w *klebasev1.Write, conds ...*klebasev1.Condition,
) (uint64, error) {
	res, err := s.rpc.Batch(ctx, &klebasev1.BatchRequest{
		Store: s.name, Conditions: conds, Writes: []*klebasev1.Write{w},
	})
	return res.GetLsn(), err
}

func put(key, value []byte) *klebasev1.Write {
	return &klebasev1.Write{Key: key, Op: &klebasev1.Write_Put{Put: value}}
}

// wrap adds the name of the call to err, and turns the codes that have a name into their error.
func wrap(call string, err error) error {
	if err == nil {
		return nil
	}
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		err = ErrStoreNotFound
	case connect.CodeAlreadyExists:
		err = ErrStoreExists
	}
	return fmt.Errorf("client: %s: %w", call, err)
}
