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

func codexSocket() string {
	if v := os.Getenv("SLACK_CODEX_SOCKET"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex", "app-server-control", "app-server-control.sock")
}

type codexClient struct {
	ws  *websocket.Conn
	ids atomic.Int64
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
		if out, serr := exec.CommandContext(ctx, "codex", "app-server", "daemon", "start").CombinedOutput(); serr != nil {
			return nil, fmt.Errorf("codex app-server at %s: %v (daemon start: %v: %s)", sock, err, serr, strings.TrimSpace(string(out)))
		}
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

// call sends one request and waits for its response, skipping notifications (and refusing any server request,
// such as an approval, since nobody is here to answer it: those belong to Codex's own UI).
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
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := c.ws.ReadJSON(&m); err != nil {
			return nil, fmt.Errorf("%s: %w", method, err)
		}
		if m.ID == nil || m.Method != "" {
			continue // a notification, or a request meant for an interactive client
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

// sendToCodex starts a turn with body on the named thread. The turn carries on in the daemon after we hang up.
func sendToCodex(threadName, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := dialCodex(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	id, err := c.slackThread(ctx, threadName)
	if err != nil {
		return err
	}
	input := []any{map[string]any{"type": "text", "text": body}}
	// mid-turn already (Ed typing at it, or a previous Slack request): steer the running turn instead
	if turn, err := c.activeTurn(ctx, id); err == nil && turn != "" {
		if _, err := c.call(ctx, "turn/steer", map[string]any{"threadId": id, "expectedTurnId": turn, "input": input}); err == nil {
			return nil
		}
		// the turn ended in between: start a new one
	}
	params := map[string]any{"threadId": id, "input": input}
	if m := os.Getenv("SLACK_CODEX_MODEL"); m != "" {
		params["model"] = m
	}
	_, err = c.call(ctx, "turn/start", params)
	return err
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
