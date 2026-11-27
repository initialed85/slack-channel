package main

import (
	"fmt"
	"strings"
)

// A runtime is the agent the daemon hands queued requests to. SLACK_RUNTIME picks it:
//
//	claude-code (default)  a running interactive Claude Code session, over its local messaging socket (deliver.go)
//	codex                  one long-running `codex app-server` the daemon owns and drives over stdio (codex.go)
type runtime interface {
	// ready says whether target can take a request now. When it can't, why is a note for the Slack thread
	// (posted once), or "" to wait quietly.
	ready(target string) (ok bool, why string)
	// send hands over one request; from names who it's from, body already carries the reply how-to.
	send(target, from, body string, meta map[string]string) error
	// howTo is appended to each request: how the agent answers back into Slack.
	howTo(bin, owner string, meta map[string]string) string
}

func newRuntime(name string, b *bridge, stateDir string) (runtime, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "claude", "claude-code":
		return claudeRuntime{}, nil
	case "codex":
		return newCodexRuntime(b, stateDir), nil
	}
	return nil, fmt.Errorf("unknown SLACK_RUNTIME %q (want claude-code or codex)", name)
}

// claudeRuntime delivers into a running interactive Claude Code session; the session replies with `slack-channel say`.
type claudeRuntime struct{}

func (claudeRuntime) ready(target string) (bool, string) {
	if _, ok := findSession(target); ok {
		return true, ""
	}
	return false, fmt.Sprintf("no session called `%s` is running; I'll hand this over when one is (live: %s)",
		target, strings.Join(sessionNames(), ", "))
}

func (claudeRuntime) send(target, from, body string, _ map[string]string) error {
	sess, ok := findSession(target)
	if !ok {
		return fmt.Errorf("session %s went away", target)
	}
	if err := sendToSession(sess, from, body); err != nil {
		return err
	}
	logf("delivered to session %s (pid %d)", sess.Name, sess.PID)
	return nil
}

func (claudeRuntime) howTo(bin, owner string, meta map[string]string) string {
	return replyHowTo(bin, owner, meta)
}
