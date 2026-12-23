package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Xiemo911/vpn-provision-agent/internal/config"
	"github.com/Xiemo911/vpn-provision-agent/internal/protocol"
)

// fakeServer is a control server that hands out queued actions one per poll
// and records every request in order.
type fakeServer struct {
	mu         sync.Mutex
	queue      []protocol.Action
	resultCode int  // status returned for /result; 0 means 200
	pollOffset *int // poll_offset_seconds sent with each poll; nil leaves it out
	events     []string
}

func (f *fakeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/agent/poll":
		f.events = append(f.events, "poll")
		resp := protocol.PollResponse{Actions: []protocol.Action{}, PollOffsetSeconds: f.pollOffset}
		if len(f.queue) > 0 {
			resp.Actions = f.queue[:1]
			f.queue = f.queue[1:]
		}
		_ = json.NewEncoder(w).Encode(resp)
	case "/api/agent/result":
		var res protocol.ActionResult
		_ = json.NewDecoder(r.Body).Decode(&res)
		code := f.resultCode
		if code == 0 {
			code = http.StatusOK
		}
		f.events = append(f.events, "result "+res.ID+" "+http.StatusText(code))
		w.WriteHeader(code)
		_, _ = w.Write([]byte("{}"))
	case "/api/agent/progress":
		var p protocol.ProgressReport
		_ = json.NewDecoder(r.Body).Decode(&p)
		f.events = append(f.events, "progress "+p.ID+" "+p.Message)
		_, _ = w.Write([]byte("{}"))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeServer) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeServer) takeEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := f.events
	f.events = nil
	return ev
}

func newTestAgent(t *testing.T, f *fakeServer) *Agent {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := reportRetryDelay
	reportRetryDelay = time.Millisecond
	t.Cleanup(func() { reportRetryDelay = old })
	dir := t.TempDir()
	return New(&config.Config{
		ServerURL:           srv.URL,
		Token:               "token",
		AgentID:             "agent",
		PollIntervalSeconds: 60,
		XrayConfigPath:      dir + "/xray.json",
		AmneziaWGConfigPath: dir + "/awg0.conf",
	}, "test", "host")
}

// Unknown action types fail at once without touching the system, which is
// all these tests need from the dispatcher.
func action(id string) protocol.Action {
	return protocol.Action{ID: id, Type: "test_noop"}
}

func expectEvents(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n  got  %q\n  want %q", got, want)
	}
}

func TestDrainRunsQueuedActionsBackToBack(t *testing.T) {
	f := &fakeServer{queue: []protocol.Action{action("a1"), action("a2")}}
	a := newTestAgent(t, f)

	a.drain(context.Background())

	expectEvents(t, f.takeEvents(),
		"poll", "result a1 OK",
		"poll", "result a2 OK",
		"poll")
}

func TestUnreportedResultIsResentBeforeNextPoll(t *testing.T) {
	f := &fakeServer{queue: []protocol.Action{action("a1"), action("a2")}, resultCode: http.StatusBadGateway}
	a := newTestAgent(t, f)

	// The server can't take results: a1's is retried, queued, and polling
	// stops instead of fetching a2 ahead of it.
	a.drain(context.Background())
	expectEvents(t, f.takeEvents(),
		"poll",
		"result a1 Bad Gateway", "result a1 Bad Gateway", "result a1 Bad Gateway",
		"result a1 Bad Gateway")
	if len(a.unsent) != 1 {
		t.Fatalf("unsent = %d, want 1", len(a.unsent))
	}

	// Once it recovers, a1's result goes in first, then work resumes.
	f.set(func() { f.resultCode = 0 })
	a.drain(context.Background())
	expectEvents(t, f.takeEvents(),
		"result a1 OK",
		"poll", "result a2 OK",
		"poll")
	if len(a.unsent) != 0 {
		t.Fatalf("unsent = %d after recovery, want 0", len(a.unsent))
	}
}

func TestRejectedResultIsNotQueued(t *testing.T) {
	f := &fakeServer{queue: []protocol.Action{action("a1")}, resultCode: http.StatusUnauthorized}
	a := newTestAgent(t, f)

	a.drain(context.Background())

	expectEvents(t, f.takeEvents(), "poll", "result a1 Unauthorized", "poll")
	if len(a.unsent) != 0 {
		t.Fatalf("unsent = %d, want 0", len(a.unsent))
	}
}

func TestStaleQueuedResultIsDropped(t *testing.T) {
	f := &fakeServer{}
	a := newTestAgent(t, f)
	a.unsent = []protocol.ActionResult{{ID: "old", Timestamp: time.Now().Add(-2 * maxUnsentAge).Unix()}}

	a.drain(context.Background())

	expectEvents(t, f.takeEvents(), "poll")
	if len(a.unsent) != 0 {
		t.Fatalf("unsent = %d, want 0", len(a.unsent))
	}
}

// A script's progress lines reach the control server while the action runs,
// before its result.
func TestProgressLinesAreSentDuringTheAction(t *testing.T) {
	params, _ := json.Marshal(map[string]string{
		"command": "echo 'NULLSIFY_PROGRESS: Step one'; echo noise; echo 'NULLSIFY_PROGRESS: Step two'",
	})
	f := &fakeServer{queue: []protocol.Action{{ID: "a1", Type: protocol.ActionRunCommand, Params: params}}}
	a := newTestAgent(t, f)
	a.cfg.AllowRunCommand = true

	a.drain(context.Background())

	expectEvents(t, f.takeEvents(),
		"poll",
		"progress a1 Step one", "progress a1 Step two",
		"result a1 OK",
		"poll")
}

func TestNextPollInWaitsForTheAgentsSlot(t *testing.T) {
	minute := time.Minute
	at := func(sec float64) time.Time {
		// 2026-12-23 15:00:00 UTC is a whole minute in Unix time.
		return time.Unix(1798038000, 0).Add(time.Duration(sec * float64(time.Second)))
	}
	cases := []struct {
		now   float64
		phase time.Duration
		want  time.Duration
	}{
		{40, 12 * time.Second, 32 * time.Second},           // slot later this minute
		{12, 12 * time.Second, 60 * time.Second},           // just polled at the slot
		{11.5, 12 * time.Second, 60500 * time.Millisecond}, // slot too close: next one
		{50, 12 * time.Second, 82 * time.Second},           // 22s away is under half a minute
		{10, 12 * time.Second, 62 * time.Second},           // a new phase doesn't poll twice
		{0, 0, 60 * time.Second},
	}
	for _, c := range cases {
		if got := nextPollIn(at(c.now), minute, c.phase); got != c.want {
			t.Errorf("now :%v, phase %s: got %s, want %s", c.now, c.phase, got, c.want)
		}
	}

	// Every wait lands on the slot, between half and one and a half intervals.
	for ms := 0; ms < 60000; ms += 250 {
		now := at(float64(ms) / 1000)
		got := nextPollIn(now, minute, 17*time.Second)
		if got < 30*time.Second || got >= 90*time.Second || positionIn(now.Add(got), minute) != 17*time.Second {
			t.Fatalf("now +%dms: wait %s doesn't land on :17 within 30-90s", ms, got)
		}
	}
}

func TestAgentPollsAtTheSecondTheServerGives(t *testing.T) {
	f := &fakeServer{}
	a := newTestAgent(t, f)
	start := a.phase

	// An older control server sends no offset: the agent keeps its own.
	a.drain(context.Background())
	if a.phase != start {
		t.Fatalf("phase changed to %s without an offset from the server", a.phase)
	}

	for _, c := range []struct {
		offset int
		want   time.Duration
	}{{17, 17 * time.Second}, {0, 0}, {75, 15 * time.Second}} {
		offset := c.offset
		f.set(func() { f.pollOffset = &offset })
		a.drain(context.Background())
		if a.phase != c.want {
			t.Errorf("offset %d: phase %s, want %s", c.offset, a.phase, c.want)
		}
	}
}
