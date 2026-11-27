package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a fake `codex app-server` when FAKE_CODEX_APP_SERVER=1 (it's started as `<bin> app-server`).
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_CODEX_APP_SERVER") == "1" {
		fakeAppServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeAppServer answers just enough of the protocol: each agent message says how the thread was loaded and which
// turn of this process it is, echoing the request's first line.
func fakeAppServer() {
	out := json.NewEncoder(os.Stdout)
	loadedHow, turns := map[string]string{}, 0
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		var m struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(sc.Bytes(), &m)
		if m.ID == nil {
			continue // initialized, or an answer to a request we never send
		}
		var p struct {
			ThreadID string `json:"threadId"`
			Input    []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.Unmarshal(m.Params, &p)
		switch m.Method {
		case "initialize":
			_ = out.Encode(map[string]any{"id": *m.ID, "result": map[string]any{}})
		case "thread/start":
			loadedHow["T-new"] = "fresh"
			_ = out.Encode(map[string]any{"id": *m.ID, "result": map[string]any{"thread": map[string]any{"id": "T-new"}}})
		case "thread/resume":
			if p.ThreadID == "T-gone" {
				_ = out.Encode(map[string]any{"id": *m.ID, "error": map[string]any{"code": -32600, "message": "no rollout found"}})
				continue
			}
			loadedHow[p.ThreadID] = "resumed"
			_ = out.Encode(map[string]any{"id": *m.ID, "result": map[string]any{"thread": map[string]any{"id": p.ThreadID}}})
		case "turn/start":
			turns++
			_ = out.Encode(map[string]any{"id": *m.ID, "result": map[string]any{"turn": map[string]any{"id": "U", "status": "inProgress"}}})
			first, _, _ := strings.Cut(p.Input[0].Text, "\n")
			text := fmt.Sprintf("%s turn %d: %s", loadedHow[p.ThreadID], turns, first)
			if strings.Contains(p.Input[0].Text, "stay quiet") {
				text = noReply
			}
			_ = out.Encode(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": p.ThreadID, "item": map[string]any{"type": "agentMessage", "text": "thinking..."}}})
			_ = out.Encode(map[string]any{"method": "item/completed", "params": map[string]any{"threadId": p.ThreadID, "item": map[string]any{"type": "agentMessage", "text": text}}})
			_ = out.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": p.ThreadID, "turn": map[string]any{"status": "completed"}}})
		default:
			_ = out.Encode(map[string]any{"id": *m.ID, "error": map[string]any{"code": -32601, "message": "unknown"}})
		}
	}
}

func TestNewRuntime(t *testing.T) {
	logger = log.New(io.Discard, "", 0)
	for name, want := range map[string]string{"": "main.claudeRuntime", "claude-code": "main.claudeRuntime", "Codex": "*main.codexRuntime"} {
		rt, err := newRuntime(name, &bridge{}, t.TempDir())
		if err != nil || fmt.Sprintf("%T", rt) != want {
			t.Errorf("newRuntime(%q) = %T, %v; want %s", name, rt, err, want)
		}
	}
	if _, err := newRuntime("gemini", &bridge{}, t.TempDir()); err == nil {
		t.Error("an unknown runtime should be an error")
	}
}

func TestCodexRuntime(t *testing.T) {
	logger = log.New(io.Discard, "", 0)
	t.Setenv("FAKE_CODEX_APP_SERVER", "1")
	t.Setenv("SLACK_CODEX_BIN", os.Args[0])
	state := t.TempDir()
	r := newCodexRuntime(&bridge{}, state)
	replies, dones := make(chan string, 10), make(chan string, 10)
	r.reply = func(meta map[string]string, text string) { replies <- meta["ts"] + " " + text }
	r.done = func(meta map[string]string) { dones <- meta["ts"] }

	ask := func(ts, kind, body string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for ok, _ := r.ready("slack"); !ok; ok, _ = r.ready("slack") {
			if time.Now().After(deadline) {
				t.Fatal("previous turn never finished")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := r.send("slack", "slack:Ed", body, map[string]string{"channel": "C1", "ts": ts, "kind": kind}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want string) {
		t.Helper()
		select {
		case got := <-replies:
			if got != want {
				t.Fatalf("reply %q, want %q", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no reply, wanted %q", want)
		}
	}

	ask("1.1", "", "hello")
	expect("1.1 fresh turn 1: Slack message relayed from slack:Ed:")
	if got := <-dones; got != "1.1" {
		t.Fatalf("done on %s", got)
	}
	ask("1.2", "", "again")
	expect("1.2 fresh turn 2: Slack message relayed from slack:Ed:") // same thread, still loaded: no resume
	<-dones

	// an untagged follow-up that isn't for it: no reply, no reaction
	ask("1.3", "followup", "stay quiet")
	ask("1.4", "followup", "and this one")
	expect("1.4 fresh turn 4: Slack message relayed from slack:Ed:")
	select {
	case got := <-dones:
		t.Fatalf("follow-ups must not get a done reaction (got one on %s)", got)
	default:
	}

	// the thread was remembered on disk
	raw, _ := os.ReadFile(filepath.Join(state, "codex-threads.json"))
	if !strings.Contains(string(raw), `"slack": "T-new"`) {
		t.Fatalf("threads file: %s", raw)
	}

	// the process dies: the next request starts a new one and resumes the same thread
	old := r.proc
	old.kill()
	for !old.dead() {
		time.Sleep(10 * time.Millisecond)
	}
	r.lastTry = time.Time{}
	ask("1.5", "", "after a crash")
	expect("1.5 resumed turn 1: Slack message relayed from slack:Ed:")
	if r.proc == old {
		t.Fatal("expected a new process")
	}

	// a remembered thread Codex no longer has: start a fresh one
	r.mu.Lock()
	r.threads["slack"] = "T-gone"
	r.mu.Unlock()
	r.proc.kill()
	for !r.proc.dead() {
		time.Sleep(10 * time.Millisecond)
	}
	r.lastTry = time.Time{}
	ask("1.6", "", "lost thread")
	expect("1.6 fresh turn 1: Slack message relayed from slack:Ed:")
	r.proc.kill()
	for !r.proc.dead() { // let its reader finish logging before another test swaps the logger
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCodexHowTo(t *testing.T) {
	r := &codexRuntime{}
	out := r.howTo("bin", "Ed", map[string]string{"channel": "C1", "ts": "1.1", "thread_ts": "0.9", "channel_name": "#ops"})
	for _, want := range []string{noReply, "bin read C1 0.9", "#ops"} {
		if !strings.Contains(out, want) {
			t.Errorf("howTo missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, " say ") {
		t.Error("codex replies are posted by the daemon; the how-to shouldn't point at say")
	}
}

// TestCodexLive drives the real `codex app-server` (two turns, read-only sandbox) to check the protocol still matches
// and context carries between turns. Opt in: SLACK_CODEX_LIVE=1 go test -run CodexLive ./...
func TestCodexLive(t *testing.T) {
	if os.Getenv("SLACK_CODEX_LIVE") != "1" {
		t.Skip("set SLACK_CODEX_LIVE=1 to run against your installed codex")
	}
	logger = log.New(os.Stderr, "", 0)
	t.Setenv("SLACK_CODEX_SANDBOX", "read-only")
	t.Setenv("SLACK_CODEX_CWD", t.TempDir())
	r := newCodexRuntime(&bridge{}, t.TempDir())
	replies := make(chan string, 2)
	r.reply = func(_ map[string]string, text string) { replies <- text }
	r.done = func(map[string]string) {}
	for i, q := range []string{"Remember the word mango. Reply with just OK.", "Which word did I ask you to remember? Reply with just the word."} {
		for ok, _ := r.ready("live"); !ok; ok, _ = r.ready("live") {
			time.Sleep(100 * time.Millisecond)
		}
		if err := r.send("live", "slack:test", q, map[string]string{"channel": "C", "ts": "1"}); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-replies:
			t.Logf("turn %d: %q", i+1, got)
			if i == 1 && !strings.Contains(strings.ToLower(got), "mango") {
				t.Fatalf("context didn't carry: %q", got)
			}
		case <-time.After(3 * time.Minute):
			t.Fatal("no reply")
		}
	}
	r.proc.kill()
	for !r.proc.dead() {
		time.Sleep(10 * time.Millisecond)
	}
}
