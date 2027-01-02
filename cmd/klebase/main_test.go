package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	klebasev1 "github.com/fredcamps/klebase/gen/klebase/v1"
	"github.com/fredcamps/klebase/gen/klebase/v1/klebasev1connect"
)

// TestMain lets the tests start this test binary as the real program.
func TestMain(m *testing.M) {
	if os.Getenv("KLEBASE_TEST_MAIN") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// program returns a command that runs klebase with a config file of these lines.
func program(t *testing.T, lines ...string) *exec.Cmd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "klebase.conf")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], path)
	cmd.Env = append(os.Environ(), "KLEBASE_TEST_MAIN=1")
	return cmd
}

var listening = regexp.MustCompile(`msg=listening addr=(\S+)`)

// start runs klebase on dir and returns it with a client, when it listens.
func start(t *testing.T, dir string) (*exec.Cmd, klebasev1connect.KlebaseServiceClient) {
	t.Helper()
	cmd := program(t, "data_dir = "+dir, "listen = localhost:0")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for lines := bufio.NewScanner(stderr); lines.Scan(); {
		if m := listening.FindStringSubmatch(lines.Text()); m != nil {
			return cmd, klebasev1connect.NewKlebaseServiceClient(
				connect.NewClient(connecthttp.NewTransport(http.DefaultClient, "http://"+m[1])))
		}
		fmt.Fprintln(&log, lines.Text())
	}
	t.Fatalf("klebase does not listen: %v\n%s", cmd.Wait(), log.String())
	return nil, nil
}

// API spec test 4a (P1): SIGINT and SIGTERM stop the program without an error, and the next
// start has the data.
func TestStopAndStartAgain(t *testing.T) {
	dir := t.TempDir()
	for i, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGTERM} {
		cmd, c := start(t, dir)
		if i == 0 {
			if _, err := c.CreateStore(t.Context(), &klebasev1.CreateStoreRequest{Name: "users"}); err != nil {
				t.Fatal(err)
			}
		} else if got, err := c.Get(t.Context(), &klebasev1.GetRequest{Store: "users", Key: []byte("k")}); err != nil ||
			string(got.GetValue()) != fmt.Sprint(i-1) {
			t.Errorf("start %d: get = %v, %v; want %d", i, got, err, i-1)
		}
		if _, err := c.Batch(t.Context(), &klebasev1.BatchRequest{Store: "users", Writes: []*klebasev1.Write{
			{Key: []byte("k"), Op: &klebasev1.Write_Put{Put: fmt.Append(nil, i)}},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("stop with %v: %v", sig, err)
		}
	}
}

// API spec F3: the only argument is the config file, so no flag can change a setting.
func TestOnlyTheConfigFile(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{{}, {"-listen=localhost:0"}, {"-config"}, {"-listen=localhost:0", "FILE"}, {"FILE", "-listen=localhost:0"}} {
		cmd := program(t, "data_dir = "+dir, "listen = localhost:0")
		path := cmd.Args[1]
		cmd.Args = cmd.Args[:1]
		for _, arg := range args {
			cmd.Args = append(cmd.Args, strings.ReplaceAll(arg, "FILE", path))
		}
		out, err := cmd.CombinedOutput()
		if code := cmd.ProcessState.ExitCode(); code != 2 || !strings.Contains(string(out), "usage: klebase FILE") {
			t.Errorf("klebase %q: %v, code %d, %q; want code 2 and the usage", args, err, code, out)
		}
	}
}

// A program that cannot start says why and exits with 1. It never creates the data directory.
func TestCannotStart(t *testing.T) {
	used := t.TempDir()
	running, _ := start(t, used)
	missing := filepath.Join(t.TempDir(), "missing")
	for name, tc := range map[string]struct {
		cmd  *exec.Cmd
		want string
	}{
		"no data directory": {program(t, "data_dir = "+missing), "no such file or directory"},
		"bad config":        {program(t, "data = /data"), "unknown key"},
		"directory in use":  {program(t, "data_dir = "+used), "directory is in use"},
		"other machines":    {program(t, "data_dir = "+t.TempDir(), "listen = 0.0.0.0:0"), "without a login"},
	} {
		out, err := tc.cmd.CombinedOutput()
		if code := tc.cmd.ProcessState.ExitCode(); code != 1 || !strings.Contains(string(out), tc.want) {
			t.Errorf("%s: %v, code %d, %q; want code 1 and %q", name, err, code, out, tc.want)
		}
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the missing data directory: %v, want it still missing", err)
	}
	if err := running.Process.Kill(); err != nil {
		t.Error(err)
	}
	if err := running.Wait(); running.ProcessState.ExitCode() != -1 {
		t.Errorf("the running program: %v, want killed", err)
	}
}

type closer func() error

func (c closer) Close() error { return c() }

// P1: the node closes only after the last running request has its answer.
func TestStopWaitsForRequests(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var answered atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
		answered.Store(true)
	}))
	defer srv.Close()
	got := make(chan error, 1)
	go func() {
		res, err := http.Get(srv.URL)
		if err == nil {
			_, err = io.Copy(io.Discard, res.Body)
			err = errors.Join(err, res.Body.Close())
		}
		got <- err
	}()
	<-entered
	time.AfterFunc(50*time.Millisecond, func() { close(release) })
	closed := false
	if err := stop(srv.Config, closer(func() error {
		closed = true
		if !answered.Load() {
			t.Error("the node closed while a request was running")
		}
		return nil
	}), time.Minute); err != nil || !closed {
		t.Errorf("stop: %v, node closed %v", err, closed)
	}
	if err := <-got; err != nil {
		t.Errorf("the running request: %v", err)
	}
}

// P1: a node that cannot close, for example on a hanging disk, does not stop the exit. An error
// of the node is returned.
func TestStopFails(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)
	if err := stop(&http.Server{}, closer(func() error { <-hang; return nil }), time.Millisecond); !errors.Is(err, errSlowStop) {
		t.Errorf("a hanging node: %v, want errSlowStop", err)
	}
	broken := errors.New("broken")
	if err := stop(&http.Server{}, closer(func() error { return broken }), time.Minute); !errors.Is(err, broken) {
		t.Errorf("a broken node: %v, want its error", err)
	}
}
