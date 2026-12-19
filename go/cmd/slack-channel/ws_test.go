package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

// a bridge with Claude, Codex and Pi, following threads for a week (SLACK_FOLLOW_THREADS=168h)
func testAllAgents(t *testing.T) *bridge {
	t.Helper()
	quietLogs()
	t.Setenv("SLACK_CHANNEL_AGENTS", "claude,codex,pi")
	as, err := loadAgents()
	if err != nil {
		t.Fatal(err)
	}
	b := testBridge()
	b.agents, b.engaged, b.followTTL = as, newEngagedLog(t.TempDir()), 168*time.Hour
	for _, id := range []string{"UME", "UDAN", "UEVE", "UAARON", "UJAMES"} {
		b.names.Store(id, strings.ToLower(id[1:]))
	}
	return b
}

// Codex and Pi follow a thread they've replied in exactly as Claude does, and for as long; Pi may keep posting in it
// after its 24h delivery grant has run out.
func TestCodexAndPiFollowLikeClaude(t *testing.T) {
	b := testAllAgents(t)
	for _, kind := range []string{"claude", "codex", "pi"} {
		a := b.agent(kind)
		if b.followUp(a, "C1", "1.1", "and another thing") {
			t.Fatalf("%s: followed a thread it never replied in", kind)
		}
		b.engaged.touch(engagedKey(kind, "C1", "1.1"))
		if !b.followUp(a, "C1", "1.1", "and another thing") {
			t.Errorf("%s: doesn't follow a thread it replied in", kind)
		}
	}
	if a := b.lastAddressed("C1", "1.1", "untagged"); a == nil || a.kind != "pi" {
		t.Errorf("the untagged message goes to the last addressed (pi), got %+v", a)
	}

	h := &hub{b: b, grants: map[string]map[string]time.Time{}}
	h.grants["pi"] = map[string]time.Time{"C1/1.1": time.Now().Add(-grantTTL - time.Hour)} // delivered over a day ago
	if !h.granted("pi", "C1", "1.1") {
		t.Error("pi should still post in a thread it follows, past the delivery grant")
	}
	if h.granted("pi", "C1", "9.9") || h.granted("pi", "C2", "1.1") {
		t.Error("a thread pi isn't part of stays closed")
	}
	b.followTTL = 0
	if h.granted("pi", "C1", "1.1") {
		t.Error("with follow off, only the delivery grant counts")
	}
}

// In a multi-agent thread Pi is woken by its tag anywhere in another agent's post, not just a leading one.
func TestAgentPostWakesPiAnywhere(t *testing.T) {
	b := testAllAgents(t)
	b.agentHops = 64
	claude, codex, pi := b.agent("claude"), b.agent("codex"), b.agent("pi")
	post := replyPrefix + "agreed with Codex. @pi can you check the logs?"
	lead := leadingTags(post)
	if !b.agentPostAddresses(pi, lead, post) {
		t.Error("a mid-sentence @pi should wake pi")
	}
	if b.agentPostAddresses(codex, lead, replyPrefix+"you can @codex from here") {
		t.Error("codex still needs a leading tag")
	}
	if b.agentPostAddresses(pi, "", replyPrefix+"try `@pi say hi` in the thread") {
		t.Error("a tag in code isn't a tag")
	}
	if !b.agentPostAddresses(claude, "@claude", replyPrefix+"@claude over to you") {
		t.Error("leading tags work as before")
	}
}

func TestPeerHubAgents(t *testing.T) {
	b := testAllAgents(t)
	b.wsDelegates = map[string]bool{"UAARON": true} // a WS delegate who isn't otherwise a peer
	kinds := func(e *slack.MessageEvent) string {
		var out []string
		for _, a := range b.peerHubAgents(e) {
			out = append(out, a.kind)
		}
		return strings.Join(out, ",")
	}
	msg := func(user, thread, text string) *slack.MessageEvent {
		return &slack.MessageEvent{Msg: slack.Msg{User: user, Channel: "C1", Timestamp: "2.2", ThreadTimestamp: thread, Text: text}}
	}
	for _, c := range []struct{ user, thread, text, want string }{
		{"UDAN", "1.1", "<@UME>'s pi, what do you make of this?", "pi"},
		{"UDAN", "", replyPrefix + "<@UME>'s agents roll call", "pi"},
		{"UDAN", "1.1", "everyone's pi: thoughts?", "pi"},
		{"UDAN", "1.1", "@pi what do you think?", ""},  // a plain tag, in a thread Ed's Pi isn't in: could be anyone's Pi
		{"UEVE", "1.1", "<@UME>'s pi hi", ""},          // not a peer
		{"UME", "1.1", "<@UME>'s pi hi", ""},           // Ed's own message (or his agents' posts) go elsewhere
		{"UDAN", "1.1", "<@UME>'s claude hi", ""},      // Claude's, not Pi's
		{"UDAN", "1.1", "try `<@UME>'s pi` later", ""}, // code
		{"UAARON", "1.1", "<@UME>'s pi please", "pi"},
	} {
		if got := kinds(msg(c.user, c.thread, c.text)); got != c.want {
			t.Errorf("%s %q: got %q, want %q", c.user, c.text, got, c.want)
		}
	}
	if got := kinds(msg("UDAN", "1.1", "<@UME>'s codex, review this?")); got != "" {
		t.Errorf("codex is off by default, got %q", got)
	}
	b.peerCodex = true
	for text, want := range map[string]string{
		"<@UME>'s codex, review this?": "codex",
		"everyone's codex: thoughts?":  "",
		"<@UME>'s agents roll call":    "pi",
		"<@UME>'s pi hi":               "pi",
	} {
		if got := kinds(msg("UDAN", "1.1", text)); got != want {
			t.Errorf("SLACK_CHANNEL_PEER_CODEX=1, %q: got %q, want %q", text, got, want)
		}
	}
	if got := kinds(msg("UAARON", "1.1", "<@UME>'s agents please")); got != "pi" {
		t.Errorf("a WS-only delegate reaches Pi, not Codex, got %q", got)
	}
	b.engaged.touch(engagedKey("codex", "C1", "1.1"))
	for text, want := range map[string]string{
		"@codex hi":            "",
		"<@UAARON>'s codex hi": "",
		"<@UME>’s codex hi":    "codex",
	} {
		if got := kinds(msg("UDAN", "1.1", text)); got != want {
			t.Errorf("engaged thread, %q: got %q, want %q", text, got, want)
		}
	}
	b.peerCodex = false
	b.engaged.touch(engagedKey("pi", "C1", "1.1"))
	if got := kinds(msg("UDAN", "1.1", replyPrefix+"thanks all, and @pi can you rerun it?")); got != "pi" {
		t.Errorf("a plain @pi in a thread Ed's Pi is in should wake it, got %q", got)
	}
}

func TestWSDelegatesFromEnv(t *testing.T) {
	b := testAllAgents(t)
	b.delegates = map[string]bool{"UDAN": true, "UJAMES": true}
	if got := b.delegatesFor("pi"); !got["UJAMES"] || !got["UDAN"] {
		t.Errorf("unset: pi uses DELEGATE_AUTHORITY, got %v", got)
	}
	t.Setenv("DELEGATE_AUTHORITY_WS", " UDAN , UAARON")
	b.wsDelegates = wsDelegatesFromEnv()
	if got := b.delegatesFor("pi"); !got["UDAN"] || !got["UAARON"] || got["UJAMES"] {
		t.Errorf("set: it replaces DELEGATE_AUTHORITY for pi, got %v", got)
	}
	for _, kind := range []string{"claude", "codex"} {
		if got := b.delegatesFor(kind); !got["UJAMES"] || got["UAARON"] {
			t.Errorf("%s keeps DELEGATE_AUTHORITY, got %v", kind, got)
		}
	}
	t.Setenv("DELEGATE_AUTHORITY_WS", "")
	if got := wsDelegatesFromEnv(); got == nil || len(got) != 0 {
		t.Errorf("set but empty: no WS delegates (not a fallback), got %v", got)
	}
}

// fakePeerSlack answers what dispatchPeerTo asks Slack: the thread so far, a permalink, names.
func fakePeerSlack(t *testing.T, thread []slack.Message) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "conversations.replies"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": thread})
		case strings.HasSuffix(r.URL.Path, "chat.getPermalink"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "permalink": "https://x.slack.com/p"})
		case strings.HasSuffix(r.URL.Path, "users.info"):
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "user": map[string]any{"id": r.FormValue("user"), "name": strings.ToLower(r.FormValue("user"))}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// DELEGATE_AUTHORITY_WS decides delegate authority for Pi: someone on DELEGATE_AUTHORITY only drops to peer
// rules there, while Claude still treats them as a delegate.
func TestPeerToPiUsesWSDelegates(t *testing.T) {
	b := testAllAgents(t)
	b.peerLast, b.peerMaxTurns, b.ownerName = map[string]time.Time{}, 64, "Ed"
	b.peers["UJAMES"], b.peers["UAARON"] = true, true
	b.delegates = map[string]bool{"UJAMES": true, "UAARON": true}
	b.wsDelegates = map[string]bool{"UAARON": true}
	srv := fakePeerSlack(t, []slack.Message{{Msg: slack.Msg{User: "UJAMES", Text: "hi", Timestamp: "1.1"}}})
	b.api = slack.New("xoxc-test", slack.OptionAPIURL(srv.URL+"/"))
	var mu sync.Mutex
	got := map[string]map[string]string{}
	b.deliver = func(content string, meta map[string]string) {
		mu.Lock()
		defer mu.Unlock()
		got[meta["peer_id"]+"/"+meta["agent"]] = meta
	}
	for i, peer := range []string{"UJAMES", "UAARON"} {
		ts := []string{"1.1", "2.2"}[i] // a thread each: the per-thread pacing would otherwise hold the second for 20s
		b.dispatchPeerTo(b.agent("pi"), "C1", ts, "", peer, "<@UME>'s pi do the thing", "human")
		b.dispatchPeerTo(b.agent("claude"), "C1", ts, "", peer, "<@UME>'s claude do the thing", "human")
	}
	for key, want := range map[string]string{"UJAMES/pi": "", "UAARON/pi": "1", "UJAMES/": "1", "UAARON/": "1"} {
		m := got[key]
		if m == nil {
			t.Fatalf("%s: not delivered", key)
		}
		if m["delegate"] != want {
			t.Errorf("%s: delegate=%q, want %q", key, m["delegate"], want)
		}
	}
	if m := got["UJAMES/pi"]; m["target"] != "slack" || m["peer_kind"] != "human" {
		t.Errorf("pi delivery meta: %v", m)
	}
	if out := hubHowTo("Ed", got["UJAMES/pi"]); !strings.Contains(out, "NOT from Ed") {
		t.Errorf("pi's footer must say it isn't Ed:\n%s", out)
	}
	if out := hubHowTo("Ed", got["UAARON/pi"]); !strings.Contains(out, "delegated near-equivalent authority") {
		t.Errorf("pi's footer for a WS delegate:\n%s", out)
	}
}
