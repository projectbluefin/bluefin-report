package ui

import (
	"context"
	"errors"
	"testing"
	"time"

	"codeberg.org/puregotk/puregotk/v4/glib"
)

// A failed or timed-out sign-in must be told apart from one the user cancelled, which stays silent.
func TestStartSignInReportsCancelled(t *testing.T) {
	errGH := errors.New("exit status 1")
	fail := func(context.Context, []byte, func(string), ...string) error { return errGH }
	wait := func(ctx context.Context, _ []byte, _ func(string), _ ...string) error {
		<-ctx.Done()
		return errGH
	}
	for _, c := range []struct {
		name      string
		gh        func(context.Context, []byte, func(string), ...string) error
		timeout   time.Duration
		cancel    bool
		cancelled bool
	}{
		{"gh fails", fail, time.Minute, false, false},
		{"times out", wait, time.Millisecond, false, false},
		{"user cancels", wait, time.Minute, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			finished := false
			cancel := startSignIn(c.gh, c.timeout, func(string, string) {}, func(err error, cancelled bool) {
				finished = true
				if !errors.Is(err, errGH) || cancelled != c.cancelled {
					t.Errorf("done(%v, %v), want (%v, %v)", err, cancelled, errGH, c.cancelled)
				}
			})
			defer cancel()
			if c.cancel {
				cancel()
			}
			time.Sleep(50 * time.Millisecond) // let the attempt end, and its context be released, before the main loop runs
			main := glib.MainContextDefault()
			for deadline := time.Now().Add(10 * time.Second); !finished; {
				if time.Now().After(deadline) {
					t.Fatal("sign-in never finished")
				}
				if !main.Iteration(false) {
					time.Sleep(time.Millisecond)
				}
			}
		})
	}
}
