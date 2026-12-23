// Package agent contains the main polling loop.
package agent

import (
	"context"
	"errors"
	"log"
	"time"

	"github.com/Xiemo911/vpn-provision-agent/internal/actions"
	"github.com/Xiemo911/vpn-provision-agent/internal/amneziawg"
	"github.com/Xiemo911/vpn-provision-agent/internal/api"
	"github.com/Xiemo911/vpn-provision-agent/internal/config"
	"github.com/Xiemo911/vpn-provision-agent/internal/protocol"
	"github.com/Xiemo911/vpn-provision-agent/internal/system"
	"github.com/Xiemo911/vpn-provision-agent/internal/xray"
)

// Agent ties together config, the API client, and the action dispatcher.
type Agent struct {
	cfg        *config.Config
	api        *api.Client
	dispatcher *actions.Dispatcher
	xray       *xray.Manager
	amneziawg  *amneziawg.Manager
	version    string
	hostname   string
	startTime  time.Time

	// unsent holds results the control server hasn't acknowledged (it was
	// unreachable, e.g. mid-deploy), oldest first. They're resent before the
	// next poll, so a backend restart doesn't lose an install's outcome.
	// Kept in memory only: an agent restart drops them.
	unsent []protocol.ActionResult

	// lastHeal is when a dead AmneziaWG daemon was last restarted.
	lastHeal time.Time

	// phase is where in each poll interval this agent polls (Unix time
	// modulo the interval). It starts as the moment the agent started, and
	// follows the control server's poll_offset_seconds once it sends one.
	phase time.Duration
}

// healRetryDelay spaces out restarts of a dead AmneziaWG daemon, so one that
// keeps dying isn't restarted on every poll.
const healRetryDelay = 5 * time.Minute

// maxUnsent bounds the resend queue; past it the oldest result is dropped.
const maxUnsent = 100

// maxUnsentAge is how long a queued result keeps being resent. By then the
// control server has failed the action as stalled and ignores it anyway, and
// a result it keeps rejecting must not block polling forever.
const maxUnsentAge = time.Hour

// reportAttempts and reportRetryDelay set how hard a fresh result is pushed
// before it's queued for the next poll instead.
const reportAttempts = 3

var reportRetryDelay = 5 * time.Second

// New builds an Agent from config.
func New(cfg *config.Config, version, hostname string) *Agent {
	mgr := xray.New(cfg.XrayConfigPath)
	awgMgr := amneziawg.New(cfg.AmneziaWGConfigPath)
	now := time.Now()
	return &Agent{
		cfg:        cfg,
		api:        api.New(cfg.ServerURL, cfg.Token, cfg.AgentID),
		dispatcher: actions.NewDispatcher(cfg, mgr, awgMgr),
		xray:       mgr,
		amneziawg:  awgMgr,
		version:    version,
		hostname:   hostname,
		startTime:  now,
		phase:      positionIn(now, cfg.PollInterval()),
	}
}

// Run polls until the context is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	log.Printf("agent %s started, polling %s every %s", a.cfg.AgentID, a.cfg.ServerURL, a.cfg.PollInterval())

	// Poll once immediately so a fresh agent registers without waiting.
	a.drain(ctx)

	for {
		timer := time.NewTimer(nextPollIn(time.Now(), a.cfg.PollInterval(), a.phase))
		select {
		case <-ctx.Done():
			timer.Stop()
			log.Printf("agent shutting down")
			return nil
		case <-timer.C:
			a.drain(ctx)
		}
	}
}

// positionIn returns where t falls within a repeating interval: Unix time
// modulo the interval.
func positionIn(t time.Time, interval time.Duration) time.Duration {
	return time.Duration(t.UnixNano() % int64(interval))
}

// nextPollIn returns how long to wait from now until the next poll slot: the
// next moment whose position in the interval is phase. A drain has just
// polled, so a slot less than half an interval away is skipped; that also
// keeps a new phase from the control server from causing an extra poll. The
// wait is between half an interval and one and a half intervals.
func nextPollIn(now time.Time, interval, phase time.Duration) time.Duration {
	wait := phase - positionIn(now, interval)
	for wait < interval/2 {
		wait += interval
	}
	return wait
}

// setPollOffset moves this agent's poll slot to the second the control
// server gave it.
func (a *Agent) setPollOffset(seconds int) {
	interval := a.cfg.PollInterval()
	phase := time.Duration(seconds) * time.Second % interval
	if phase < 0 {
		phase += interval
	}
	if phase != a.phase {
		log.Printf("polling at %s past each %s, as the control server asks", phase, interval)
		a.phase = phase
	}
}

// drain polls until the control server has nothing more queued. The server
// hands out one action per poll, so this runs a multi-step install's steps
// back to back instead of one per poll interval.
func (a *Agent) drain(ctx context.Context) {
	for ctx.Err() == nil && a.tick(ctx) {
	}
}

// tick resends any unacknowledged results, then polls and runs what it gets.
// It reports whether it ran any action.
func (a *Agent) tick(ctx context.Context) bool {
	// Results go back in the order the actions ran; polling before they're
	// in would let the server hand out a step whose predecessor failed.
	if !a.flushUnsent(ctx) {
		return false
	}

	// Before the status goes out, so it reports awg0 as it is after any
	// restart.
	a.healAmneziaWG(ctx)

	req := protocol.PollRequest{
		AgentID:   a.cfg.AgentID,
		Hostname:  a.hostname,
		Version:   a.version,
		Timestamp: time.Now().Unix(),
		Status:    a.status(ctx),
	}

	resp, err := a.api.Poll(ctx, req)
	if err != nil {
		if errors.Is(err, api.ErrUnauthorized) {
			log.Printf("poll error: %v (check token/agent_id in the agent config)", err)
		} else {
			log.Printf("poll error: %v", err)
		}
		return false
	}
	if resp.PollOffsetSeconds != nil {
		a.setPollOffset(*resp.PollOffsetSeconds)
	}
	if len(resp.Actions) == 0 {
		return false
	}

	log.Printf("received %d action(s)", len(resp.Actions))
	for _, action := range resp.Actions {
		log.Printf("executing action %s (%s)", action.ID, action.Type)
		result := a.dispatcher.Execute(system.WithProgress(ctx, a.progressReporter(ctx, action.ID)), action)
		if result.Success {
			log.Printf("action %s succeeded", action.ID)
		} else {
			log.Printf("action %s failed: %s", action.ID, result.Error)
		}
		a.report(ctx, result)
	}
	return true
}

// progressTimeout bounds one progress report: the script's output waits on
// it, and progress is only nice to have.
const progressTimeout = 5 * time.Second

// progressReporter returns the function an action's scripts report their
// progress lines to: each one is sent to the control server, best effort.
func (a *Agent) progressReporter(ctx context.Context, actionID string) func(string) {
	return func(msg string) {
		log.Printf("action %s: %s", actionID, msg)
		pctx, cancel := context.WithTimeout(ctx, progressTimeout)
		defer cancel()
		if err := a.api.ReportProgress(pctx, actionID, msg); err != nil {
			log.Printf("failed to report progress of %s: %v", actionID, err)
		}
	}
}

// report sends a result, retrying briefly, and queues it for resending if
// the control server still can't take it.
func (a *Agent) report(ctx context.Context, result protocol.ActionResult) {
	var err error
	for attempt := 1; attempt <= reportAttempts; attempt++ {
		if err = a.api.ReportResult(ctx, result); err == nil {
			return
		}
		if errors.Is(err, api.ErrUnauthorized) {
			// The server no longer knows this agent (e.g. its server was just
			// deleted); no retry will change that.
			log.Printf("dropping result for %s: %v", result.ID, err)
			return
		}
		if attempt < reportAttempts {
			select {
			case <-ctx.Done():
				attempt = reportAttempts
			case <-time.After(reportRetryDelay):
			}
		}
	}
	log.Printf("failed to report result for %s, will resend: %v", result.ID, err)
	a.unsent = append(a.unsent, result)
	if len(a.unsent) > maxUnsent {
		log.Printf("dropping result for %s: resend queue full", a.unsent[0].ID)
		a.unsent = a.unsent[1:]
	}
}

// flushUnsent resends queued results in order and reports whether all of
// them got through.
func (a *Agent) flushUnsent(ctx context.Context) bool {
	for len(a.unsent) > 0 {
		result := a.unsent[0]
		if time.Since(time.Unix(result.Timestamp, 0)) > maxUnsentAge {
			log.Printf("dropping result for %s: not accepted within %s", result.ID, maxUnsentAge)
			a.unsent = a.unsent[1:]
			continue
		}
		err := a.api.ReportResult(ctx, result)
		if err != nil && !errors.Is(err, api.ErrUnauthorized) {
			log.Printf("still unable to report result for %s: %v", result.ID, err)
			return false
		}
		if err != nil {
			log.Printf("dropping result for %s: %v", result.ID, err)
		} else {
			log.Printf("reported queued result for %s", result.ID)
		}
		a.unsent = a.unsent[1:]
	}
	return true
}

// healAmneziaWG restarts awg0 if its daemon died while the service still
// counts as started; see amneziawg.Manager.RestartIfDown.
func (a *Agent) healAmneziaWG(ctx context.Context) {
	if time.Since(a.lastHeal) < healRetryDelay {
		return
	}
	restarted, err := a.amneziawg.RestartIfDown(ctx)
	if !restarted {
		return
	}
	a.lastHeal = time.Now()
	if err != nil {
		log.Printf("AmneziaWG daemon was down, restart failed: %v", err)
		return
	}
	log.Printf("AmneziaWG daemon was down, restarted it")
}

func (a *Agent) status(ctx context.Context) protocol.AgentStatus {
	return protocol.AgentStatus{
		XrayInstalled: a.xray.IsInstalled(),
		XrayRunning:   a.xray.IsRunning(ctx),
		XrayVersion:   a.xray.Version(ctx),

		AmneziaWGInstalled: a.amneziawg.IsInstalled(),
		AmneziaWGRunning:   a.amneziawg.IsRunning(ctx),
		AmneziaWGVersion:   a.amneziawg.Version(ctx),

		UptimeSeconds: int64(time.Since(a.startTime).Seconds()),

		Capabilities: protocol.Capabilities,
	}
}
