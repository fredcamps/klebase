package server_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/fredcamps/klebase/internal/server"
)

// API spec test 4 (P3): without a login, only programs on this machine may connect. Every
// refused request tries to create a store, and no store may appear.
func TestAccess(t *testing.T) {
	n, _, url := start(t)
	port := url[strings.LastIndex(url, ":"):]
	for _, tc := range []struct {
		name    string
		host    string
		headers map[string]string
		want    int
	}{
		{"program", "127.0.0.1" + port, nil, http.StatusOK},
		{"name", "localhost" + port, nil, http.StatusOK},
		{"upper case", "LOCALHOST" + port, nil, http.StatusOK},
		{"IPv6", "[::1]" + port, nil, http.StatusOK},
		{"IPv6 without a port", "[::1]", nil, http.StatusOK},
		{"without a port", "localhost", nil, http.StatusOK},
		{"own web page", "localhost" + port, map[string]string{"Origin": "http://localhost" + port}, http.StatusOK},

		// DNS rebinding: for the browser, the page and the server have the same origin.
		{"DNS rebinding", "evil.com" + port, map[string]string{"Origin": "http://evil.com" + port,
			"Sec-Fetch-Site": "same-origin"}, http.StatusForbidden},
		{"other name", "localhost.evil.com" + port, nil, http.StatusForbidden},
		{"other machine", "192.168.1.5" + port, nil, http.StatusForbidden},
		{"every network", "0.0.0.0" + port, nil, http.StatusForbidden},

		{"other web page", "localhost" + port, map[string]string{"Origin": "http://evil.com"}, http.StatusForbidden},
		{"other web page, new browser", "localhost" + port, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"other port", "localhost" + port, map[string]string{"Origin": "http://localhost:1"}, http.StatusForbidden},
	} {
		before := n.Snapshot().LSN()
		store := strings.NewReplacer(" ", "-", ",", "").Replace(strings.ToLower(tc.name))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
			url+"/klebase.v1.KlebaseService/CreateStore", strings.NewReader(`{"name":"`+store+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = tc.host
		req.Header.Set("Content-Type", "application/json")
		for name, value := range tc.headers {
			req.Header.Set(name, value)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := res.Body.Close(); err != nil {
			t.Error(err)
		}
		written := n.Snapshot().LSN() != before
		if res.StatusCode != tc.want || written != (tc.want == http.StatusOK) {
			t.Errorf("%s: status %d, written %v; want %d", tc.name, res.StatusCode, written, tc.want)
		}
	}
}

// API spec test 4 (P3): Listen refuses every address that other machines could reach, before it
// tries to listen there.
func TestListen(t *testing.T) {
	const remote = "without a login"
	for addr, want := range map[string]string{ // a part of the error; empty if it must work
		"localhost:0":   "",
		"127.0.0.1:0":   "",
		":0":            remote, // every network
		"0.0.0.0:0":     remote,
		"[::]:0":        remote,
		"192.168.1.5:0": remote,
		"my-pc:0":       remote, // a name can move to another address
		"127.0.0.1":     "missing port",
		"localhost:x":   "unknown port",
	} {
		l, err := server.Listen(addr)
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("listen on %q: %v, want %q", addr, err, want)
		}
		if err == nil {
			if err := l.Close(); err != nil {
				t.Error(err)
			}
		}
	}
}
