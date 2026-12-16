package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCheckHubAddr(t *testing.T) {
	for addr, ok := range map[string]bool{"127.0.0.1:8765": true, "localhost:1": true, "[::1]:2": true, "0.0.0.0:8765": false, "100.64.1.2:8765": false} {
		if err := checkHubAddr(addr, false); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
	if err := checkHubAddr("100.64.1.2:8765", true); err != nil {
		t.Errorf("allow remote: %v", err)
	}
}

func TestParseTokens(t *testing.T) {
	got := parseTokens(" pi=abc , codex = , bad, Claude=x=y")
	if len(got) != 2 || got["pi"] != "abc" || got["claude"] != "x=y" {
		t.Errorf("%v", got)
	}
}

var quietLogger sync.Once

// quietLogs silences logging once for the whole test binary: hub handlers from an earlier test can still be logging
// as they shut down, so the logger must not be swapped under them.
func quietLogs() { quietLogger.Do(func() { logger = log.New(io.Discard, "", 0) }) }

func testHub(t *testing.T) (*hub, string) {
	t.Helper()
	quietLogs()
	t.Setenv("SLACK_CHANNEL_AGENTS", "claude,pi")
	as, err := loadAgents()
	if err != nil {
		t.Fatal(err)
	}
	h := &hub{b: &bridge{agents: as}, tokens: map[string]string{"pi": "s3cret"}, conns: map[string]*hubConn{}, grants: map[string]map[string]time.Time{}}
	srv := httptest.NewServer(http.HandlerFunc(h.serveAgent))
	t.Cleanup(srv.Close)
	return h, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func dialHub(t *testing.T, url string, reg hubMsg) (*websocket.Conn, hubMsg) {
	t.Helper()
	ws, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	_ = ws.WriteJSON(reg)
	_ = ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	var m hubMsg
	if err := ws.ReadJSON(&m); err != nil {
		t.Fatal(err)
	}
	return ws, m
}

func TestHubRegisterAndDeliver(t *testing.T) {
	h, url := testHub(t)
	if _, m := dialHub(t, url, hubMsg{Type: "register", Kind: "pi", Name: "slack", Token: "wrong"}); m.Type != "error" {
		t.Fatalf("a wrong token should be refused, got %+v", m)
	}
	if _, m := dialHub(t, url, hubMsg{Type: "register", Kind: "codex", Name: "x", Token: "s3cret"}); m.Type != "error" {
		t.Fatalf("a kind without a token should be refused, got %+v", m)
	}
	if err := h.deliver("pi", "1", "hi", map[string]string{"channel": "C0TESTCH1", "ts": "1.2"}); err == nil {
		t.Fatal("delivering with nobody connected should fail (so the inbox keeps it)")
	}

	ws, m := dialHub(t, url, hubMsg{Type: "register", Kind: "pi", Name: "slack", Token: "s3cret"})
	if m.Type != "registered" || m.Kind != "pi" || m.Name != "slack" {
		t.Fatalf("register: %+v", m)
	}
	if h.granted("pi", "C0TESTCH1", "1.2") {
		t.Fatal("nothing delivered yet, so nothing granted")
	}
	if err := h.deliver("pi", "req-0", "early", map[string]string{"channel": "C0TESTCH1", "ts": "1.2"}); err == nil {
		t.Fatal("before Slack login, delivery waits (its tool calls would fail)")
	}
	slackUp(h, fakeSlack(t)) // a fake Slack, so the request's images are looked up there rather than on slack.com
	if err := h.deliver("pi", "req-1", "please look", map[string]string{"channel": "C0TESTCH1", "ts": "1.2", "agent": "pi"}); err != nil {
		t.Fatal(err)
	}
	var req hubMsg
	if err := ws.ReadJSON(&req); err != nil || req.Type != "request" || req.ID != "req-1" || req.Text != "please look" || req.Meta["channel"] != "C0TESTCH1" {
		t.Fatalf("request: %+v %v", req, err)
	}
	if !h.granted("pi", "C0TESTCH1", "1.2") || h.granted("pi", "C0TESTCH1", "9.9") || h.granted("claude", "C0TESTCH1", "1.2") {
		t.Error("the grant should cover exactly the delivered thread, for that agent")
	}

	// a thread that wasn't delivered is refused before anything else
	_ = ws.WriteJSON(hubMsg{Type: "call", ID: "c0", Tool: "say", Args: map[string]any{"channel": "C0TESTCH9", "thread_ts": "9.9", "text": "x"}})
	var refused hubMsg
	if err := ws.ReadJSON(&refused); err != nil || refused.ID != "c0" || !strings.Contains(refused.Error, "wasn't delivered") {
		t.Fatalf("ungranted say: %+v %v", refused, err)
	}
	// tools need Slack; without it the call comes back as an error result, not a dropped connection
	_ = ws.WriteJSON(hubMsg{Type: "call", ID: "c1", Tool: "say", Args: map[string]any{"channel": "C0TESTCH1", "thread_ts": "1.2", "text": "x"}})
	var res hubMsg
	if err := ws.ReadJSON(&res); err != nil || res.Type != "result" || res.ID != "c1" || res.Error == "" {
		t.Fatalf("result: %+v %v", res, err)
	}
}

func TestHubRefusesBrowsers(t *testing.T) {
	_, url := testHub(t)
	_, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"https://evil.example"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("a browser origin should be refused: %v %v", err, resp)
	}
}

func TestHubHowTo(t *testing.T) {
	out := hubHowTo("Ed", map[string]string{"channel": "C1", "ts": "1.2", "agent": "pi", "channel_name": "#x"})
	for _, want := range []string{"action=say channel=C1 thread_ts=1.2", "marked as Pi", `"@pi ..."`, "action=react channel=C1 ts=1.2 emoji=+1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestHubGrants(t *testing.T) {
	h, _ := testHub(t)
	h.b.agents = nil
	// a threaded request: the thread, and the request message itself (for its +1)
	if err := h.deliver("pi", "1", "x", nil); err == nil {
		t.Fatal("nobody connected")
	}
	h.grant("pi", "C0TESTCH1", "1.0")
	h.grant("pi", "C0TESTCH1", "1.5")
	if !h.granted("pi", "C0TESTCH1", "1.5") || h.granted("pi", "C0TESTCH1", "1.6") {
		t.Error("exact message grants")
	}
	// a top-level look report: say with no thread_ts needs the topLevel grant
	if sayThread(map[string]any{}) != topLevel || sayThread(map[string]any{"thread_ts": "1.0"}) != "1.0" {
		t.Error("sayThread")
	}
	if _, err := h.call(&agent{kind: "pi"}, "say", map[string]any{"channel": "D0LOOKDM1", "text": "report"}); err == nil || !strings.Contains(err.Error(), "wasn't delivered") {
		t.Errorf("top-level say without a grant: %v", err)
	}
	h.grant("pi", "D0LOOKDM1", topLevel)
	if _, err := h.call(&agent{kind: "pi"}, "say", map[string]any{"channel": "D0LOOKDM1", "text": "report"}); err == nil || strings.Contains(err.Error(), "wasn't delivered") {
		t.Errorf("top-level say with the grant should get past it (then fail: no Slack): %v", err)
	}
}

func TestHubGrantUndo(t *testing.T) {
	h, _ := testHub(t)
	h.grant("pi", "C0TESTCH1", "1.0")
	undo := h.grantAll("pi", [][2]string{{"C0TESTCH1", "1.0"}, {"C0TESTCH1", "2.0"}})
	if !h.granted("pi", "C0TESTCH1", "2.0") {
		t.Fatal("granted before the send")
	}
	undo()
	if h.granted("pi", "C0TESTCH1", "2.0") || !h.granted("pi", "C0TESTCH1", "1.0") {
		t.Error("undo removes only what this delivery added")
	}
}

func TestHubUndoKeepsNewerGrant(t *testing.T) {
	h := &hub{grants: map[string]map[string]time.Time{}}
	undoOld := h.grantAll("pi", [][2]string{{"C0TESTCH1", "1.0"}})
	h.grantAll("pi", [][2]string{{"C0TESTCH1", "1.0"}}) // a newer delivery to the same thread succeeds
	undoOld()                                           // the old send failed
	if !h.granted("pi", "C0TESTCH1", "1.0") {
		t.Error("the old delivery's undo must not take away the newer delivery's grant")
	}
	undo := h.grantAll("pi", [][2]string{{"C0TESTCH1", "2.0"}})
	undo()
	if h.granted("pi", "C0TESTCH1", "2.0") {
		t.Error("an undo with nothing newer removes the grant")
	}
}
