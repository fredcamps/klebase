package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fredcamps/klebase/pkg/client"
)

// API spec test 5: the real program, the real disk and the SDK. kill -9 stops klebase several
// times on the same data, during many writes or just after them. After each start, every
// confirmed write is there. A write without an answer is there completely, or not at all.
//
// This does not prove that the program calls fsync, because the operating system survives: the
// crash tests in internal/ do.
func TestSmokeKill(t *testing.T) {
	const kills, writers = 5, 8
	type write struct {
		key     string
		version uint64
		err     error
	}
	// The last digit of the key gives the length, so that a kill hits frames of many sizes.
	value := func(key string) string {
		digit := int(key[len(key)-1] - '0')
		return strings.Repeat(key+" ", 1+20*digit)
	}
	dir := t.TempDir()
	saved := map[string]uint64{} // the version of each confirmed write
	var unknown []string         // the keys of the last round without an answer
	for round := range kills + 1 {
		cmd, conn := start(t, dir)
		s := conn.Session()
		users := s.Store("users")
		if round == 0 {
			if err := s.CreateStore(t.Context(), "users"); err != nil {
				t.Fatal(err)
			}
		}
		for _, key := range unknown {
			got, err := users.Get(t.Context(), []byte(key))
			if errors.Is(err, client.ErrKeyNotFound) {
				continue
			}
			if err != nil || string(got.Value) != value(key) {
				t.Errorf("round %d: %s, no answer: %q, %v; want its value or nothing", round, key, got.Value, err)
			}
			saved[key] = got.Version // from now on it must stay
		}
		unknown = nil
		for key, version := range saved {
			got, err := users.Get(t.Context(), []byte(key))
			if err != nil || string(got.Value) != value(key) || got.Version != version {
				t.Errorf("round %d: %s, confirmed: %q version %d, %v; want version %d",
					round, key, got.Value, got.Version, err, version)
			}
		}
		if round == kills {
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Error(err)
			}
			if err := errors.Join(conn.Close(), cmd.Wait()); err != nil {
				t.Errorf("the last stop: %v", err)
			}
			break
		}

		answers := make(chan write)
		var stop atomic.Bool
		var running sync.WaitGroup
		for w := range writers {
			running.Go(func() {
				for i := 0; !stop.Load(); i++ {
					key := fmt.Sprintf("round%d/writer%d/%d", round, w, i)
					version, err := users.Put(t.Context(), []byte(key), []byte(value(key)))
					answers <- write{key, version, err}
					if err != nil {
						return
					}
				}
			})
		}
		go func() { running.Wait(); close(answers) }()

		// A kill during writes finds damaged and lost writes. But a busy log can hide a write that
		// was confirmed too early, so every second kill waits until all writes have their answer.
		idle := round%2 == 1
		killAfter, confirmed := 1+rand.IntN(200), 0
		for a := range answers {
			if a.err != nil {
				if idle || confirmed < killAfter {
					t.Fatalf("round %d: %s before the kill: %v", round, a.key, a.err)
				}
				unknown = append(unknown, a.key)
				continue
			}
			saved[a.key] = a.version
			confirmed++
			if confirmed != killAfter {
				continue
			}
			if idle {
				stop.Store(true)
			} else if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		}
		if idle {
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		}
		if err := cmd.Wait(); cmd.ProcessState.ExitCode() != -1 {
			t.Fatalf("round %d: %v, want killed", round, err)
		}
	}
	t.Logf("%d writes checked after %d kills", len(saved), kills)
}
