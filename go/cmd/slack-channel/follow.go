package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
)

// Thread follow: once Claude has replied in a thread, your later messages in that thread reach it without the
// trigger, for followTTL after Claude's last reply there. It only follows *your* messages (colleagues still go through
// the peer convention), all of them, including ones that @mention someone else: "fix it and get @someone to look"
// is for Claude even though it names a person, and dropping it silently was worse than a turn spent on chatter.
// Everything that arrives this way is flagged as untagged, and the session is told it may be chatter and to stay
// silent unless it's plainly for it, so a follow-up that wasn't meant for Claude costs one short turn and no reply.
//
// The record of engaged threads is a small append-only file in the state dir, because `say` runs as its own process
// (the CLI, or the MCP server) while the listener that reads it is the daemon.

type engagedLog struct {
	mu   sync.Mutex
	path string
}

const engagedKeep = 500

func newEngagedLog(stateDir string) *engagedLog {
	return &engagedLog{path: filepath.Join(stateDir, "engaged.log")}
}

// touch records that Claude just replied in channel/threadTS.
// key is engagedKey(agent, channel, threadTS).
func (l *engagedLog) touch(key string) {
	if l == nil || strings.HasSuffix(key, "/") {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	// nanoseconds: two agents replying in the same second must still have an order (lastAddressed)
	_, _ = fmt.Fprintf(f, "%s\t%d\n", key, time.Now().UnixNano())
}

// lastReply returns when Claude last replied in channel/threadTS (zero if never), trimming the file as it goes.
func (l *engagedLog) lastReply(key string) time.Time {
	if l == nil || strings.HasSuffix(key, "/") {
		return time.Time{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.Open(l.path)
	if err != nil {
		return time.Time{}
	}
	var last time.Time
	var lines []string
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := s.Text()
		lines = append(lines, line)
		k, v, ok := strings.Cut(line, "\t")
		if !ok || k != key {
			continue
		}
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			t := time.Unix(0, n)
			if n < 1e12 { // written before nanoseconds: seconds
				t = time.Unix(n, 0)
			}
			if t.After(last) {
				last = t
			}
		}
	}
	f.Close()
	if len(lines) > engagedKeep*2 {
		_ = os.WriteFile(l.path, []byte(strings.Join(lines[len(lines)-engagedKeep:], "\n")+"\n"), 0o600)
	}
	return last
}

// followUp reports whether an untriggered message of yours should still reach Claude, because it's in a thread
// Claude is part of. It's only ever called for your own messages.
func (b *bridge) followUp(a *agent, channel, threadTS, text string) bool {
	if a == nil || !a.follow || isAgentPost(text) {
		return false
	}
	return b.inThread(a.kind, channel, threadTS)
}

// inThread says whether an agent is part of channel/threadTS: it replied or was tagged there within followTTL
// (SLACK_FOLLOW_THREADS). It's the one notion of thread membership every agent shares: Claude, Codex and Pi follow a
// thread for the same time, and a hub agent (Pi) may keep posting in it for as long (hub.granted).
func (b *bridge) inThread(kind, channel, threadTS string) bool {
	if b == nil || b.followTTL <= 0 || threadTS == "" {
		return false
	}
	last := b.engaged.lastReply(engagedKey(kind, channel, threadTS))
	return !last.IsZero() && time.Since(last) < b.followTTL
}

// ownerKey records that you addressed an agent in a thread yourself: you tagged it, or an untagged message of yours
// went to it.
func ownerKey(kind, channel, threadTS string) string {
	return "owner/" + engagedKey(kind, channel, threadTS)
}

// lastAddressed picks the agent that hears an untagged message of yours: among the agents following the thread, the
// one that last replied or was tagged; nil if none follows. Agents you addressed there yourself come first, so one
// that's only in the thread because another agent tagged it doesn't take over your conversation.
func (b *bridge) lastAddressed(channel, threadTS, text string) *agent {
	var best *agent
	var bestAt time.Time
	bestOwner := false
	for _, a := range b.agentList() {
		if !b.followUp(a, channel, threadTS, text) {
			continue
		}
		owner := b.engaged.lastReply(ownerKey(a.kind, channel, threadTS))
		byOwner := !owner.IsZero() && time.Since(owner) < b.followTTL
		at := b.engaged.lastReply(engagedKey(a.kind, channel, threadTS))
		if best == nil || (byOwner && !bestOwner) || (byOwner == bestOwner && at.After(bestAt)) {
			best, bestAt, bestOwner = a, at, byOwner
		}
	}
	return best
}

// markUnread puts your read marker back to just before Claude's reply, so the reply shows up as unread for you
// (Slack marks it read, because as far as it knows you wrote it). In a thread that's the thread's own marker
// (subscriptions.thread.mark, which the web client uses; there's no public API for thread read state).
func (b *bridge) markUnread(channel, threadTS, replyTS string) error {
	before := tsBefore(replyTS)
	if threadTS == "" || threadTS == replyTS {
		return b.webAPI("conversations.mark", url.Values{"channel": {channel}, "ts": {before}})
	}
	return b.webAPI("subscriptions.thread.mark", url.Values{
		"channel": {channel}, "thread_ts": {threadTS}, "ts": {before}, "read": {"0"},
	})
}

// tsBefore is the Slack timestamp one microsecond before ts.
func tsBefore(ts string) string {
	sec, frac, ok := strings.Cut(ts, ".")
	s, err1 := strconv.ParseInt(sec, 10, 64)
	us, err2 := strconv.ParseInt(frac, 10, 64)
	if !ok || err1 != nil || err2 != nil {
		return ts
	}
	t := s*1_000_000 + us - 1
	return fmt.Sprintf("%d.%06d", t/1_000_000, t%1_000_000)
}

// webAPI calls a Slack web API method the slack-go client doesn't wrap, with the same token and cookie.
func (b *bridge) webAPI(method string, form url.Values) error {
	return b.webAPIInto(method, form, nil)
}

// webAPIInto is webAPI that also decodes the response into out (when not nil). A 429 comes back as slack-go's
// RateLimitedError, so withRetry waits it out.
func (b *bridge) webAPIInto(method string, form url.Values, out any) error {
	b.mu.RLock()
	token, d := b.token, b.d
	b.mu.RUnlock()
	if token == "" {
		return fmt.Errorf("%s: not logged in", method)
	}
	form.Set("token", token)
	base := b.webAPIBase
	if base == "" {
		base = "https://" + b.workspace + ".slack.com/api/"
	}
	req, err := http.NewRequest("POST", base+method, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 30 * time.Second, Transport: &cookieTransport{d: d, base: http.DefaultTransport}}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		after, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return &slack.RateLimitedError{RetryAfter: time.Duration(max(after, 1)) * time.Second}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	var status struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &status); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	if !status.OK {
		return fmt.Errorf("%s: %s", method, status.Error)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("%s: %w", method, err)
		}
	}
	return nil
}
