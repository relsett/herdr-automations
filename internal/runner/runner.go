// Package runner executes one automation end to end and records every state
// transition in the history log. What it means to provision a workspace or get
// an agent to do something lives behind the host seam; what is left here is the
// lifecycle: skip an overlapping run, record what happened, decide whether a
// failure was a failure at all.
package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/DnzzL/herdr-automations/internal/config"
	"github.com/DnzzL/herdr-automations/internal/history"
	"github.com/DnzzL/herdr-automations/internal/host"
	"github.com/DnzzL/herdr-automations/internal/notify"
)

// Runner runs automations on a host. It holds the in-flight set, which used to
// be a package global that the daemon reached into to decide whether it could
// re-exec itself.
type Runner struct {
	host     host.Host
	notifier *notify.Notifier
	inFlight sync.Map
	// gate runs an automation's gate command; a field so tests need no shell.
	gate func(a config.Automation, timeout time.Duration) (string, int, error)
}

// New returns a Runner that works through h. Its notifier is nil, so it stays
// silent — the board and the CLI's `run` build one this way on purpose (see
// runner.record).
func New(h host.Host) *Runner { return &Runner{host: h, gate: shellGate} }

// NewWith returns a Runner that also toasts through n.
func NewWith(h host.Host, n *notify.Notifier) *Runner {
	return &Runner{host: h, notifier: n, gate: shellGate}
}

// Default returns a Runner driving the real Herdr.
func Default() *Runner { return New(host.New()) }

// Busy reports whether any automation is mid-run.
func (r *Runner) Busy() bool {
	busy := false
	r.inFlight.Range(func(_, _ any) bool { busy = true; return false })
	return busy
}

// Run executes the automation synchronously.
//
// Overlapping runs of the same automation are skipped rather than queued: if
// the 9:00 run is still working at 10:00, the 10:00 occurrence is dropped and
// recorded as such.
func (r *Runner) Run(a config.Automation, trigger history.Trigger) error {
	if _, busy := r.inFlight.LoadOrStore(a.Name, true); busy {
		r.record(history.NewID(a.Name, ""), a.Name, trigger, history.StatusSkipped, host.Session{},
			"previous run still in flight")
		return fmt.Errorf("%s: previous run still in flight, skipped", a.Name)
	}
	defer r.inFlight.Delete(a.Name)

	id := history.NewID(a.Name, "")
	if a.Gate != "" {
		out, code, err := r.gate(a, gateTimeout)
		switch {
		case err != nil:
			r.record(id, a.Name, trigger, history.StatusFailed, host.Session{}, "gate: "+err.Error())
			return fmt.Errorf("%s: gate: %w", a.Name, err)
		case code == 1:
			r.record(id, a.Name, trigger, history.StatusSkipped, host.Session{}, gateReason(out))
			return nil
		case code != 0:
			msg := fmt.Sprintf("gate exited %d: %s", code, gateReason(out))
			r.record(id, a.Name, trigger, history.StatusFailed, host.Session{}, msg)
			return fmt.Errorf("%s: %s", a.Name, msg)
		}
		if out = strings.TrimSpace(out); out != "" {
			a.Prompt = strings.TrimRight(a.Prompt, "\n") + "\n\n" + out + "\n"
		}
	}
	r.record(id, a.Name, trigger, history.StatusScheduled, host.Session{}, "")

	session, err := r.host.Provision(a)
	if err != nil {
		r.record(id, a.Name, trigger, history.StatusFailed,
			host.Session{WorkspaceID: session.WorkspaceID}, err.Error())
		return err
	}
	r.record(id, a.Name, trigger, history.StatusRunning, session, "")

	timeout := time.Duration(a.TimeoutMinutes) * time.Minute
	if err := r.host.Do(session, a, timeout); err != nil {
		r.record(id, a.Name, trigger, statusFor(err), session, err.Error())
		return err
	}
	r.record(id, a.Name, trigger, history.StatusDone, session, "")
	return nil
}

// statusFor decides how a run that ended in err is remembered. Only a workspace
// closed under the run is not a failure.
func statusFor(err error) history.Status {
	if errors.Is(err, host.ErrCancelled) {
		return history.StatusCancelled
	}
	return history.StatusFailed
}

// record is the only writer of run history, which is what makes it the only
// caller of notify: the two cannot drift apart, and a future status inherits
// its notification for free without runner filtering anything.
func (r *Runner) record(id, name string, trigger history.Trigger, st history.Status, s host.Session, errMsg string) {
	err := history.Append(history.Record{
		RunID: id, Automation: name, Trigger: trigger, Status: st, At: time.Now(),
		WorkspaceID: s.WorkspaceID, PaneID: s.PaneID, Error: errMsg,
	})
	if err != nil {
		log.Printf("history append failed: %v", err)
	}
	r.notifier.Outcome(name, st, errMsg)
}

// gateTimeout bounds a gate command: it is meant to be a quick check, and a
// hung one must not hold the automation's in-flight slot forever.
const gateTimeout = 5 * time.Minute

// shellGate runs the gate with sh in the automation's repo. Its exit code is
// returned as is; err is reserved for a command that could not run or ran out
// of time.
func shellGate(a config.Automation, timeout time.Duration) (string, int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", a.Gate)
	cmd.Dir = a.Repo
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(out), -1, fmt.Errorf("timed out after %s", timeout)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode(), nil
	}
	if err != nil {
		return string(out), -1, err
	}
	return string(out), 0, nil
}

// gateReason is the last line the gate printed, or a plain default: enough for
// the board to say why a run did not happen.
func gateReason(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		return last
	}
	return "gate: nothing to do"
}
