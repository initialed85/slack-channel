package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

func TestParseBang(t *testing.T) {
	trigger := testAgents(t).agent("claude").trigger
	for text, want := range map[string]bangCmd{
		"@claude !ls -la":            {cmd: "ls -la"},
		"  @claude   !ls":            {cmd: "ls"},
		"@claude:other !ls":          {cmd: "ls", target: "other"},
		"@claude !!bao token lookup": {cmd: "bao token lookup", private: true},
		"@claude !a &amp;&amp; b &gt; c 2&gt;&amp;1 &lt; d":          {cmd: "a && b > c 2>&1 < d"},
		"@claude !echo &amp;lt;":                                     {cmd: "echo &lt;"},
		"@claude !echo “hi there” ‘x’ —all":                          {cmd: `echo "hi there" 'x' --all`},
		"@claude `!echo “hi”`":                                       {cmd: "echo “hi”"},
		"@claude !`ls -la`":                                          {cmd: "ls -la"},
		"@claude !!```\nls\npwd\n```":                                {cmd: "ls\npwd", private: true},
		"@claude !echo `date`":                                       {cmd: "echo `date`"},
		"@claude !curl <https://a.example/x?a=1&amp;b=2>":            {cmd: "curl https://a.example/x?a=1&b=2"},
		"@claude !ping <http://a.example|a.example>":                 {cmd: "ping a.example"},
		"@claude !git log --author=<mailto:a@b.example|a@b.example>": {cmd: "git log --author=a@b.example"},
	} {
		if got, ok := parseBang(trigger, text); !ok || got != want {
			t.Errorf("%q: got %+v, %v; want %+v", text, got, ok, want)
		}
	}
	for _, text := range []string{
		"@claude hello", "@claude! wake up", "@claude !!! wake up", "@claude ! hello", "@claude !", "@claude !!",
		"hey @claude !ls", "@claude do !ls", "!ls", "@codex !ls", "@claude", "> @claude !ls", "`@claude !ls`",
	} {
		if got, ok := parseBang(trigger, text); ok {
			t.Errorf("%q is not a command: %+v", text, got)
		}
	}
	if c, ok := parseBang(trigger, "@claude !echo <@U123>"); !ok || c.refused == "" {
		t.Errorf("a mention can't be run as typed: %+v", c)
	}
}

// bangBridge is a bridge on a fake Slack, and what it posted and delivered.
func bangBridge(t *testing.T) (b *bridge, delivered chan string, posts func() []string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHELL", "/bin/bash")
	b = testAgents(t)
	var mu sync.Mutex
	var posted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		resp := map[string]any{"ok": true}
		switch r.URL.Path {
		case "/conversations.open":
			resp["channel"] = map[string]any{"id": "DSELF"}
		case "/chat.postMessage":
			mu.Lock()
			posted = append(posted, r.Form.Get("channel")+" "+r.Form.Get("text"))
			mu.Unlock()
			resp["channel"], resp["ts"] = r.Form.Get("channel"), "9.9"
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	b.api = slack.New("xoxc-test", slack.OptionAPIURL(srv.URL+"/"))
	b.selfID, b.ownerName, b.bang, b.bangTimeout = "UME", "Ed", true, 10*time.Second
	b.seenLog = newSeenLog(t.TempDir())
	delivered = make(chan string, 10)
	b.deliver = func(content string, meta map[string]string) { delivered <- meta["kind"] + "\n" + content }
	return b, delivered, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), posted...) }
}

var bangEventN atomic.Int64

// bangEvent is a message typed just now, with a timestamp of its own.
func bangEvent(user, text string) *slack.MessageEvent {
	return &slack.MessageEvent{Msg: slack.Msg{Channel: "C1", User: user, Text: text, ClientMsgID: "typed",
		Timestamp: fmt.Sprintf("%d.%06d", time.Now().Unix(), bangEventN.Add(1))}}
}

func waitFor(t *testing.T, ch chan string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(15 * time.Second):
		t.Fatal("nothing delivered")
		return ""
	}
}

func TestBangGivesClaudeTheOutput(t *testing.T) {
	b, got, posts := bangBridge(t)
	e := bangEvent("UME", "@claude !echo out-$((40+2)); echo err >&amp;2; exit 3")
	b.onMessage(e, "rtm")
	s := waitFor(t, got)
	for _, want := range []string{"bang\n", "out-42", "err", "exit code 3"} {
		if !strings.Contains(s, want) {
			t.Errorf("want %q in:\n%s", want, s)
		}
	}
	b.onMessage(e, "rtm") // the same message again must not run again
	select {
	case s := <-got:
		t.Errorf("ran twice: %s", s)
	case <-time.After(300 * time.Millisecond):
	}
	if p := posts(); len(p) != 0 {
		t.Errorf("the bridge itself posts nothing: %q", p)
	}
}

func TestPrivateBangHidesTheOutput(t *testing.T) {
	b, got, posts := bangBridge(t)
	b.onMessage(bangEvent("UME", "@claude !!echo sec-$((40+2))'&lt;x&gt;'; echo err-$((1+1)) >&amp;2"), "rtm")
	s := waitFor(t, got)
	if strings.Contains(s, "sec-42") || strings.Contains(s, "err-2") {
		t.Fatalf("Claude got private output:\n%s", s)
	}
	if !strings.Contains(s, "exit code 0") || !strings.Contains(s, "only to Ed's own DM") {
		t.Errorf("Claude should get the result:\n%s", s)
	}
	p := posts()
	if len(p) != 1 || !strings.HasPrefix(p[0], "DSELF ") || !strings.Contains(p[0], "sec-42&lt;x&gt;") || !strings.Contains(p[0], "err-2") {
		t.Fatalf("want one post, to the DM with yourself: %q", p)
	}

	// and nothing that shows messages to an agent shows that one
	_, text, _ := strings.Cut(p[0], " ")
	if out := b.render("DSELF", []slack.Message{{Msg: slack.Msg{User: "UME", Text: text, Timestamp: "9.9"}}}, false, false); strings.Contains(out, "sec-42") {
		t.Errorf("render shows it: %s", out)
	}
	b.onMessage(bangEvent("UME", text+" @claude @codex hi"), "rtm")
	b.onEdit("DSELF", "9.9", "", "UME", text, text+" @claude", "10.1", "rtm")
	select {
	case s := <-got:
		t.Errorf("the private post woke an agent: %s", s)
	case <-time.After(300 * time.Millisecond):
	}
}

// Only a new message you typed, arriving live, may run.
func TestBangRefusals(t *testing.T) {
	b, got, _ := bangBridge(t)
	mark := filepath.Join(t.TempDir(), "ran")
	text := "@claude !touch " + mark
	noClient := bangEvent("UME", text)
	noClient.ClientMsgID = ""
	old := bangEvent("UME", text)
	old.Timestamp = fmt.Sprintf("%d.000001", time.Now().Add(-time.Hour).Unix())
	for name, c := range map[string]struct {
		e   *slack.MessageEvent
		via string
	}{
		"sweep": {bangEvent("UME", text), "sweep"}, "edit": {bangEvent("UME", text), "rtm edit"},
		"not typed": {noClient, "rtm"}, "late": {old, "rtm"},
	} {
		b.onMessage(c.e, c.via)
		if s := waitFor(t, got); !strings.Contains(s, "did NOT run it") {
			t.Errorf("%s: %s", name, s)
		}
	}
	for name, e := range map[string]*slack.MessageEvent{
		"someone else": bangEvent("UDAN", text), "no user": bangEvent("", text), "an agent": bangEvent("UME", replyPrefix+text),
	} {
		if b.onBang(e, "rtm") {
			t.Errorf("%s: treated as a command", name)
		}
	}
	b.bang = false
	if b.onBang(bangEvent("UME", text), "rtm") {
		t.Error("off unless SLACK_CHANNEL_BANG=1")
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("a refused command ran")
	}
}

func TestRunShell(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("SLACK_CHANNEL_AGENT_TOKENS", "pi=hunter2")
	dir := t.TempDir()
	if out, st := runShell("env; pwd", dir, 10*time.Second); st != "exit code 0" || strings.Contains(out.text(), "hunter2") || !strings.Contains(out.text(), filepath.Base(dir)) {
		t.Errorf("%s: %s", st, out.text())
	}
	start := time.Now()
	if _, st := runShell("sleep 30 | cat", dir, 300*time.Millisecond); !strings.HasPrefix(st, "killed") || time.Since(start) > 10*time.Second {
		t.Errorf("timeout: %s after %s", st, time.Since(start))
	}
	if out, st := runShell("echo first; head -c 200000 /dev/zero | tr '\\0' x; echo last", dir, 10*time.Second); st != "exit code 0" ||
		len(out.text()) > 2*bangOutputKeep+100 || !strings.HasPrefix(out.text(), "first") || !strings.HasSuffix(out.text(), "last\n") || !strings.Contains(out.text(), "bytes cut") {
		t.Errorf("long output: %s, %d bytes", st, len(out.text()))
	}
}
