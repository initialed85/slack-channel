package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/slack-go/slack"
)

// plainSlack serves one message per ts (by author and text) and records chat.update calls.
func plainSlack(t *testing.T, msgs map[string][2]string, updates *[]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/conversations.history":
			m, ok := msgs[r.Form.Get("latest")]
			list := []any{}
			if ok {
				list = append(list, map[string]any{"type": "message", "ts": r.Form.Get("latest"), "user": m[0], "text": m[1]})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": list})
		case "/conversations.replies":
			list := []any{}
			if r.Form.Get("ts") == "9.0" {
				list = append(list, map[string]any{"type": "message", "ts": "9.1", "thread_ts": "9.0", "user": "UME", "text": "a reply"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": list})
		case "/chat.update":
			if r.Form.Get("ts") == "5.5" {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "cant_update_message"})
				return
			}
			*updates = append(*updates, r.Form.Get("text"))
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": r.Form.Get("channel"), "ts": r.Form.Get("ts")})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestEditPlain(t *testing.T) {
	var updates []string
	srv := plainSlack(t, map[string][2]string{
		"1.1": {"UME", "something I regret"},
		"2.2": {"UDAN", "Dan's message"},
		"3.3": {"UME", replyPrefix + "an agent post"},
		"4.4": {"UME", "Bot: a custom-prefixed agent post"},
		"5.5": {"UME", "an edit Slack will refuse"},
	}, &updates)
	b := testBridge()
	b.stateDir = t.TempDir()
	b.agents = []*agent{{kind: "claude", name: "Claude", prefix: replyPrefix, trigger: b.trigger}, {kind: "bot", name: "Bot", prefix: "Bot: ", trigger: regexp.MustCompile(`(?i)@bot\b`)}}
	b.api = slack.New("xoxc-test", slack.OptionAPIURL(srv.URL+"/"))

	if err := b.editPlain("C1", "1.1", "", "Knock knock. @claude who's there?"); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 1 || isAgentPost(updates[0]) || strings.Contains(updates[0], " @claude") || !strings.HasPrefix(updates[0], "Knock knock.") {
		t.Fatalf("want one unmarked, defused edit, got %q", updates)
	}
	if err := b.editPlain("C1", "2.2", "", "x"); err == nil {
		t.Fatal("edited someone else's message")
	}
	if err := b.editPlain("C1", "3.3", "", "x"); err == nil {
		t.Fatal("turned an agent post into a plain one")
	}
	if err := b.editPlain("C1", "4.4", "", "x"); err == nil {
		t.Fatal("turned a custom-prefixed agent post into a plain one")
	}
	for _, bad := range []string{"Bot: hello", "<@UOTHER>’s claude, do a thing", "everyone's pi ping", "hey @codex look", "ping @assistant now", "[@assistant] go", "@équipe", "ask <@UNOBODY> about it", "<!here> lunch", "see <#C123|chan @assistant>", "<@foo @assistant>", "<@UME>'s claude, ping"} {
		if err := b.editPlain("C1", "1.1", "", bad); err == nil {
			t.Fatalf("wrote %q, which is marked or wakes an agent", bad)
		}
	}
	if len(updates) != 1 {
		t.Fatalf("refused edits still reached Slack: %q", updates)
	}
	if err := b.editPlain("C1", "9.1", "9.0", "a better reply"); err != nil || len(updates) != 2 {
		t.Fatalf("thread reply: %v, %q", err, updates)
	}
	updates = updates[:1]
	if len(updates) != 1 {
		t.Fatalf("refused edits still reached Slack: %q", updates)
	}
	log, err := os.ReadFile(filepath.Join(b.stateDir, "plain-edits.log"))
	if err != nil {
		t.Fatal(err)
	}
	if b.isPlainEdit("C1", "1.1", "not what it was", updates[0]) || b.isPlainEdit("C1", "1.1", "", "something else") {
		t.Error("isPlainEdit matched an edit it didn't make")
	}
	if !b.isPlainEdit("C1", "1.1", "something I regret", updates[0]) {
		t.Error("isPlainEdit should match exactly the edit just made")
	}
	if b.isPlainEdit("C1", "1.1", "", updates[0]) {
		t.Error("a record should match one edit event only, so a later identical edit by hand still goes through")
	}
	if err := b.editPlain("C1", "5.5", "", "reworded"); err == nil {
		t.Fatal("a refused update should be an error")
	}
	if b.isPlainEdit("C1", "5.5", "", "reworded") {
		t.Error("a failed plain edit's record should be voided")
	}
	if err := b.editPlain("C1", "9.1", "9.0", "see <#C123ABC|general> for it"); err != nil {
		t.Errorf("a well-formed channel link should be allowed: %v", err)
	}
	var rec map[string]string
	if err := json.Unmarshal([]byte(strings.SplitN(string(log), "\n", 2)[0]), &rec); err != nil || rec["old"] != "something I regret" || rec["ts"] != "1.1" {
		t.Fatalf("audit log: %s (%v)", log, err)
	}
}
