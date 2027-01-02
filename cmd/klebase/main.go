// Command klebase runs a klebase node:
//
//	klebase klebase.conf
//
// All settings are in the config file. There are no flags.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fredcamps/klebase/internal/btree"
	"github.com/fredcamps/klebase/internal/node"
	"github.com/fredcamps/klebase/internal/server"
	"github.com/fredcamps/klebase/internal/sim"
)

// stopLimit is the longest time that a stop takes (API spec, P1).
const stopLimit = 10 * time.Second

var errSlowStop = errors.New("requests or the disk did not finish in time; the next start recovers, as after a crash")

func main() {
	if len(os.Args) != 2 || strings.HasPrefix(os.Args[1], "-") {
		fmt.Fprintln(os.Stderr, "usage: klebase FILE\n\nFILE is the config file. It holds all settings: there are no flags.")
		os.Exit(2)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(os.Args[1], log); err != nil {
		log.Error("klebase stopped", "err", err)
		os.Exit(1)
	}
}

// run opens the node, serves it until SIGINT or SIGTERM, and stops it.
func run(path string, log *slog.Logger) error {
	conf, err := readConfig(path)
	if err != nil {
		return err
	}
	fsys, err := sim.NewOSFS(conf.dataDir)
	if err != nil {
		return fmt.Errorf("data_dir: %w", err)
	}
	// Until the program listens, a signal ends it at once. That is safe: recovery can be
	// interrupted at any moment, like by a crash.
	n, err := node.Open(fsys, sim.OSRand(), btree.Empty(), log)
	if err != nil {
		return err
	}
	l, err := server.Listen(conf.listen)
	if err != nil {
		return errors.Join(err, n.Close())
	}
	ctx, restore := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer restore()
	srv := server.New(n, log)
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	log.Info("listening", "addr", l.Addr().String())
	select {
	case err = <-failed:
	case <-ctx.Done():
		restore() // a second signal ends the program at once
		log.Info("stopping")
	}
	return errors.Join(err, stop(srv, n, stopLimit))
}

// stop refuses new requests, waits for the running ones and closes the node. After limit it
// returns errSlowStop, and the program must exit.
func stop(srv *http.Server, n io.Closer, limit time.Duration) error {
	done := make(chan error, 1)
	go func() {
		err := srv.Shutdown(context.Background()) // the limit below also covers n.Close
		done <- errors.Join(err, n.Close())
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(limit):
		return errSlowStop
	}
}
