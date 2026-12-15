package main

// Delivery into Codex through its app-server daemon (`codex app-server daemon start`), which serves JSON-RPC over a
// websocket on a Unix socket (~/.codex/app-server-control/app-server-control.sock). The request goes in as a new
// turn on the thread named SLACK_CODEX_THREAD ("slack"), created if there isn't one. Codex answers in Slack itself,
// with `slack-channel say --as codex` (see replyHowTo).

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// codexSocket is the app-server control socket: SLACK_CODEX_SOCKET if set, else what `codex app-server daemon
// start` last reported (it prints the daemon's socketPath), else the default under CODEX_HOME (~/.codex).
func codexSocket() string {
	if v := os.Getenv("SLACK_CODEX_SOCKET"); v != "" {
		return v
	}
	if v, _ := codexReported.Load().(string); v != "" {
		return v
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		h, _ := os.UserHomeDir()
		home = filepath.Join(h, ".codex")
	}
	return filepath.Join(home, "app-server-control", "app-server-control.sock")
}

// codexBin finds the codex CLI: SLACK_CODEX_BIN, else PATH, else where its installers put it (a launchd service
// gets a minimal PATH, without ~/.local/bin or Homebrew).
func codexBin() string {
	if v := os.Getenv("SLACK_CODEX_BIN"); v != "" {
		return v
	}
	if p, err := exec.LookPath("codex"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	codexHome := os.Getenv("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	for _, p := range []string{
		filepath.Join(home, ".local", "bin", "codex"),
		filepath.Join(codexHome, "packages", "standalone", "current", "bin", "codex"),
		"/opt/homebrew/bin/codex",
		"/usr/local/bin/codex",
	} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return "codex"
}

var codexReported atomic.Value // the socketPath from the last `codex app-server daemon start`

// ensureCodexDaemon starts the Codex app-server daemon if it isn't running (`daemon start` is idempotent: it
// answers "alreadyRunning") and remembers the socket path it reports.
func ensureCodexDaemon(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, codexBin(), "app-server", "daemon", "start").Output()
	if err != nil {
		return "", fmt.Errorf("codex app-server daemon start: %w", err)
	}
	// the JSON is the last line; anything before it is chatter
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var st struct {
		Status     string `json:"status"`
		SocketPath string `json:"socketPath"`
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &st); err != nil {
		return "", fmt.Errorf("codex app-server daemon start: unexpected output %q", truncate(string(out), 200))
	}
	if st.SocketPath != "" {
		codexReported.Store(st.SocketPath)
	}
	return st.Status, nil
}

type codexClient struct {
	ws  *websocket.Conn
	ids atomic.Int64
	// onApproval hears about each approval Codex asked this client for (always declined: see answerServer)
	onApproval func(what string)
}

// dialCodex connects and does the initialize handshake, starting the daemon once if it isn't up.
func dialCodex(ctx context.Context) (*codexClient, error) {
	sock := codexSocket()
	d := websocket.Dialer{
		NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		HandshakeTimeout: 10 * time.Second,
	}
	ws, _, err := d.DialContext(ctx, "ws://localhost/", http.Header{})
	if err != nil {
		// dead socket: (re)start the daemon, which also tells us where its socket is now
		if _, serr := ensureCodexDaemon(ctx); serr != nil {
			return nil, fmt.Errorf("codex app-server at %s: %v (%v)", sock, err, serr)
		}
		sock = codexSocket()
		if ws, _, err = d.DialContext(ctx, "ws://localhost/", http.Header{}); err != nil {
			return nil, fmt.Errorf("codex app-server at %s: %w", sock, err)
		}
	}
	c := &codexClient{ws: ws}
	if _, err := c.call(ctx, "initialize", map[string]any{"clientInfo": map[string]any{"name": "slack-channel", "title": "Slack bridge", "version": "0.1.0"}}); err != nil {
		ws.Close()
		return nil, fmt.Errorf("codex initialize: %w", err)
	}
	if err := c.ws.WriteJSON(map[string]any{"jsonrpc": "2.0", "method": "initialized"}); err != nil {
		ws.Close()
		return nil, err
	}
	return c, nil
}

func (c *codexClient) Close() { _ = c.ws.Close() }

// call sends one request and waits for its response, skipping notifications and answering server requests
// (answerServer).
func (c *codexClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.ids.Add(1)
	if dl, ok := ctx.Deadline(); ok {
		_ = c.ws.SetReadDeadline(dl)
		_ = c.ws.SetWriteDeadline(dl)
	}
	if err := c.ws.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	for {
		var m codexMsg
		if err := c.ws.ReadJSON(&m); err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		if m.Method != "" {
			if m.ID != nil {
				c.answerServer(m)
			}
			continue
		}
		if m.ID == nil {
			continue
		}
		if string(m.ID) != fmt.Sprint(id) {
			continue
		}
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %s (%d)", method, m.Error.Message, m.Error.Code)
		}
		return m.Result, nil
	}
}

type codexMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// answerServer answers a request from Codex. Approvals are declined: an OK for Codex can't come from Slack (only
// from Ed at the terminal), so the turn carries on without it and onApproval says what was wanted. Anything else
// (user input, elicitations, auth) gets an error, since nobody is here to answer it.
func (c *codexClient) answerServer(m codexMsg) {
	var decision any
	switch m.Method {
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		decision = map[string]any{"decision": "decline"}
	case "execCommandApproval", "applyPatchApproval":
		decision = map[string]any{"decision": "denied"}
	case "item/permissions/requestApproval":
		decision = map[string]any{"permissions": map[string]any{}}
	}
	if decision == nil {
		_ = c.ws.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "the Slack bridge can't answer " + m.Method}})
		return
	}
	_ = c.ws.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_ = c.ws.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": decision})
	logf("codex: declined %s (approvals can't come from Slack)", m.Method)
	if c.onApproval != nil {
		c.onApproval(approvalWhat(m.Method, m.Params))
	}
}

// approvalWhat is a one-line description of what an approval request wanted.
func approvalWhat(method string, params json.RawMessage) string {
	var p struct {
		Command   any    `json:"command"`
		Reason    string `json:"reason"`
		GrantRoot string `json:"grantRoot"`
	}
	_ = json.Unmarshal(params, &p)
	what := "approval (" + method + ")"
	switch cmd := p.Command.(type) {
	case string:
		what = "to run `" + truncate(cmd, 200) + "`"
	case []any:
		parts := make([]string, 0, len(cmd))
		for _, x := range cmd {
			parts = append(parts, fmt.Sprint(x))
		}
		what = "to run `" + truncate(strings.Join(parts, " "), 200) + "`"
	default:
		if strings.Contains(method, "ileChange") || method == "applyPatchApproval" {
			what = "to change files"
			if p.GrantRoot != "" {
				what += " under " + p.GrantRoot
			}
		} else if strings.Contains(method, "permissions") {
			what = "extra permissions"
		}
	}
	if p.Reason != "" {
		what += " (" + truncate(p.Reason, 200) + ")"
	}
	return what
}

// watch keeps reading until the thread's turn completes (or the deadline), answering Codex's requests meanwhile.
func (c *codexClient) watch(threadID string, until time.Time) {
	_ = c.ws.SetReadDeadline(until)
	_ = c.ws.SetWriteDeadline(time.Time{}) // each answer sets its own
	for {
		var m codexMsg
		if err := c.ws.ReadJSON(&m); err != nil {
			return
		}
		if m.Method != "" && m.ID != nil {
			c.answerServer(m)
			continue
		}
		if m.Method == "turn/completed" {
			var p struct {
				ThreadID string `json:"threadId"`
			}
			if json.Unmarshal(m.Params, &p) == nil && (p.ThreadID == "" || p.ThreadID == threadID) {
				return
			}
		}
	}
}

type codexThread struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Preview   string `json:"preview"`
	Cwd       string `json:"cwd"`
	UpdatedAt int64  `json:"updatedAt"`
}

func (c *codexClient) threads(ctx context.Context, search string) ([]codexThread, error) {
	params := map[string]any{"limit": 50}
	if search != "" {
		params["searchTerm"] = search
	}
	raw, err := c.call(ctx, "thread/list", params)
	if err != nil {
		return nil, err
	}
	var res struct {
		Data []codexThread `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("thread/list: %w", err)
	}
	return res.Data, nil
}

// slackThread finds the Codex thread named name (most recently updated wins) or starts one and names it.
func (c *codexClient) slackThread(ctx context.Context, name string) (string, error) {
	ts, err := c.threads(ctx, name)
	if err != nil {
		return "", err
	}
	best := codexThread{}
	for _, t := range ts {
		if strings.EqualFold(t.Name, name) && t.UpdatedAt >= best.UpdatedAt {
			best = t
		}
	}
	if best.ID != "" {
		if _, err := c.call(ctx, "thread/resume", map[string]any{"threadId": best.ID, "excludeTurns": true}); err != nil {
			return "", err
		}
		return best.ID, nil
	}
	params := map[string]any{}
	if cwd := os.Getenv("SLACK_CODEX_CWD"); cwd != "" {
		params["cwd"] = cwd
	}
	raw, err := c.call(ctx, "thread/start", params)
	if err != nil {
		return "", err
	}
	var res struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || res.Thread.ID == "" {
		return "", fmt.Errorf("thread/start: no thread id in %s", truncate(string(raw), 200))
	}
	if _, err := c.call(ctx, "thread/name/set", map[string]any{"threadId": res.Thread.ID, "name": name}); err != nil {
		logf("codex: naming thread %s %q: %v", res.Thread.ID, name, err)
	}
	return res.Thread.ID, nil
}

// codexWatchFor bounds how long the bridge stays on a turn it started, answering approval requests: until the turn
// completes, which for a long unattended run can be hours. The bound only stops a turn that never reports
// completion from holding a connection for ever; the connection also ends when the daemon or the bridge does.
const codexWatchFor = 24 * time.Hour

// sendToCodex starts a turn with body on the named thread. The bridge stays connected until the turn completes, to
// decline any approval it asks for and report it through onApproval (nil: just decline).
//
// The approval policy is Codex's own config (what Ed runs), unless SLACK_CODEX_APPROVAL_POLICY sets one for Slack
// turns: untrusted, on-request or never.
func sendToCodex(threadName, body string, onApproval func(what string)) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := dialCodex(ctx)
	if err != nil {
		return err
	}
	c.onApproval = onApproval
	watching := false
	defer func() {
		if !watching {
			c.Close()
		}
	}()
	id, err := c.slackThread(ctx, threadName)
	if err != nil {
		return err
	}
	input := []any{map[string]any{"type": "text", "text": body}}
	// mid-turn already (Ed typing at it, or a previous Slack request): steer the running turn instead
	if turn, err := c.activeTurn(ctx, id); err == nil && turn != "" {
		if _, err := c.call(ctx, "turn/steer", map[string]any{"threadId": id, "expectedTurnId": turn, "input": input}); err == nil {
			watching = true // the steered turn can ask for approval too: stay on it until it completes
			go func() {
				defer c.Close()
				c.watch(id, time.Now().Add(codexWatchFor))
			}()
			return nil
		}
		// the turn ended in between: start a new one
	}
	params := map[string]any{"threadId": id, "input": input}
	if m := os.Getenv("SLACK_CODEX_MODEL"); m != "" {
		params["model"] = m
	}
	if p := os.Getenv("SLACK_CODEX_APPROVAL_POLICY"); p != "" {
		params["approvalPolicy"] = p
	}
	if _, err = c.call(ctx, "turn/start", params); err != nil {
		return err
	}
	watching = true
	go func() {
		defer c.Close()
		c.watch(id, time.Now().Add(codexWatchFor))
	}()
	return nil
}

// activeTurn returns the id of the thread's in-progress turn, or "".
func (c *codexClient) activeTurn(ctx context.Context, threadID string) (string, error) {
	raw, err := c.call(ctx, "thread/read", map[string]any{"threadId": threadID, "includeTurns": true})
	if err != nil {
		return "", err
	}
	var res struct {
		Thread struct {
			Turns []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"turns"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	for i := len(res.Thread.Turns) - 1; i >= 0; i-- {
		if res.Thread.Turns[i].Status == "inProgress" {
			return res.Thread.Turns[i].ID, nil
		}
	}
	return "", nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
