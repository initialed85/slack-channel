package main

// Agents: which assistants your Slack can wake, and how each one looks in Slack. Claude is delivered to a Claude Code
// session (deliver.go), Codex to the Codex app-server daemon (codex.go). Each has its own trigger, post prefix, ack
// reaction, "look into this" reaction, thread-follow mode and target (session / thread name), all from env:
//
//	SLACK_CHANNEL_AGENTS=claude,codex                (default: claude)
//	SLACK_CHANNEL_<AGENT>_TRIGGER        regex; Claude's first capture group, if any, names the session
//	SLACK_CHANNEL_<AGENT>_PREFIX         e.g. ":robot_face: *Codex:* "
//	SLACK_CHANNEL_<AGENT>_ACK_REACTION   put on your message once the agent has it
//	SLACK_CHANNEL_<AGENT>_LOOK_REACTION  your "look into this, tell me privately" reaction for that agent
//	SLACK_CHANNEL_<AGENT>_FOLLOW_MODE    follow (your untagged messages in a thread it's in reach it) | explicit
//	SLACK_CHANNEL_<AGENT>_TARGET         Claude session name / Codex thread name (default "slack")
//
// Claude's older variables (SLACK_TRIGGER, SLACK_ACK_REACTION, SLACK_LOOK_REACTION, SLACK_DEFAULT_SESSION) still work.
// Follow state is kept per agent: tagging @codex into a thread makes only Codex follow it.

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

type agent struct {
	kind    string // claude, codex
	name    string // "Claude", "Codex": how it signs its posts
	trigger *regexp.Regexp
	prefix  string
	ack     string
	look    string
	follow  bool
	target  string
}

var agentDefaults = map[string]struct{ name, trigger, ack, look, follow string }{
	"claude": {"Claude", `(?i)(?:^|[\s(])@claude(?::([A-Za-z0-9._-]+))?\b`, "eyes", "thinking_face", "follow"},
	"codex":  {"Codex", `(?i)(?:^|[\s(])@codex\b`, "brain", "face_with_monocle", "follow"},
	"pi":     {"Pi", `(?i)(?:^|[\s(])@pi\b`, "pie", "face_with_diagonal_mouth", "follow"}, // on the hub (hub.go)
	// a second Pi on someone else's machine (Ed's son's): on the hub, and owner-only (see ownerOnly)
	"augpi": {"Augie's Pi", `(?i)(?:^|[\s(])@aug-pi\b`, "pie", "face_with_diagonal_mouth", "explicit"},
}

// ownerOnly is an agent only your own typed messages reach, by its explicit tag: no colleague, delegate, broadcast
// ("everyone's …", "<@you>'s agents"), agent-to-agent or untagged thread follow-up route. For a Pi on a machine
// that isn't yours (augpi is a 6-year-old's).
func ownerOnly(kind string) bool { return kind == "augpi" }

// agentTag is the tag that reaches an agent, without the "@": its kind, or "aug-pi" for augpi.
func agentTag(kind string) string {
	if kind == "augpi" {
		return "aug-pi"
	}
	return kind
}

func lookFor(kind, look string) string {
	if ownerOnly(kind) {
		return ""
	}
	return look
}

func loadAgents() ([]*agent, error) {
	var out []*agent
	for _, kind := range strings.Split(env("SLACK_CHANNEL_AGENTS", "claude"), ",") {
		kind = strings.ToLower(strings.TrimSpace(kind))
		if kind == "" {
			continue
		}
		a, err := buildAgent(kind)
		if err != nil {
			return nil, fmt.Errorf("SLACK_CHANNEL_AGENTS: %w", err)
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("SLACK_CHANNEL_AGENTS names no agents")
	}
	return out, nil
}

// buildAgent makes one agent from its SLACK_CHANNEL_<AGENT>_* settings and defaults.
func buildAgent(kind string) (*agent, error) {
	{
		d, ok := agentDefaults[kind]
		if !ok {
			return nil, fmt.Errorf("unknown agent %q (know claude, codex, pi)", kind)
		}
		up := "SLACK_CHANNEL_" + strings.ToUpper(kind) + "_"
		trigger, ack, look, target := d.trigger, d.ack, d.look, "slack"
		if kind == "claude" { // the pre-agents names
			trigger = env("SLACK_TRIGGER", trigger)
			ack = env("SLACK_ACK_REACTION", ack)
			look = env("SLACK_LOOK_REACTION", look)
			target = env("SLACK_DEFAULT_SESSION", target)
		}
		if ownerOnly(kind) {
			look = "" // no look reaction: only a typed @aug-pi reaches it
		} else {
			trigger = env(up+"TRIGGER", trigger) // owner-only agents keep their literal tag
		}
		re, err := regexp.Compile(trigger)
		if err != nil {
			return nil, fmt.Errorf("%sTRIGGER: %w", up, err)
		}
		mode := strings.ToLower(env(up+"FOLLOW_MODE", d.follow))
		if ownerOnly(kind) {
			mode = "explicit" // not configurable: an untagged follow-up never reaches it
		}
		if mode != "follow" && mode != "explicit" {
			return nil, fmt.Errorf("%sFOLLOW_MODE=%q: want follow or explicit", up, mode)
		}
		return &agent{
			kind: kind, name: d.name, trigger: re,
			prefix: env(up+"PREFIX", ":robot_face: *"+d.name+":* "),
			ack:    env(up+"ACK_REACTION", ack),
			look:   lookFor(kind, env(up+"LOOK_REACTION", look)),
			follow: mode == "follow",
			target: env(up+"TARGET", target),
		}, nil
	}
}

// agentList is the configured agents; a bridge built without any (tests) gets Claude from its older fields.
func (b *bridge) agentList() []*agent {
	if len(b.agents) > 0 {
		return b.agents
	}
	return []*agent{{
		kind: "claude", name: "Claude", trigger: b.trigger, prefix: replyPrefix,
		ack: b.ackReaction, look: b.lookReaction, follow: true, target: b.defaultTarget,
	}}
}

// agent returns the configured agent of that kind ("" means claude), or nil.
func (b *bridge) agent(kind string) *agent {
	if kind == "" {
		kind = "claude"
	}
	for _, a := range b.agentList() {
		if a.kind == kind {
			return a
		}
	}
	return nil
}

// agentPrefixRe matches any agent's post marker (":robot_face: *Claude:*", "*Codex:*", "*Claude (Ed's):*", ...).
// Loop guards use it rather than one agent's prefix, so no agent's post ever triggers another.
var agentPrefixRe = regexp.MustCompile(`^:robot_face:\s*\*[^*\n]+\*\s*`)

func isAgentPost(text string) bool { return agentPrefixRe.MatchString(text) }

// postedBy returns the configured agent whose prefix starts text, or nil (a colleague's marker, or none).
func (b *bridge) postedBy(text string) *agent {
	for _, a := range b.agentList() {
		if strings.HasPrefix(text, a.prefix) {
			return a
		}
	}
	return nil
}

// defuse breaks every agent's trigger in text, so an agent quoting "@codex" can't wake it.
func (b *bridge) defuse(text string) string {
	for _, a := range b.agentList() {
		text = a.trigger.ReplaceAllStringFunc(text, func(m string) string { return strings.Replace(m, "@", "@\u200b", 1) })
	}
	if b.trigger != nil {
		text = b.trigger.ReplaceAllStringFunc(text, func(m string) string { return strings.Replace(m, "@", "@\u200b", 1) })
	}
	return text
}

// defuseAs is defuse for a post by agent a: with agent-to-agent on, its @-tags of other agents are kept (that's
// how it talks to them); its own tag, and every tag when agent-to-agent is off, are broken.
func (b *bridge) defuseAs(a *agent, text string) string {
	if b.agentHops <= 0 || a == nil {
		return b.defuse(text)
	}
	text = a.trigger.ReplaceAllStringFunc(text, func(m string) string { return strings.Replace(m, "@", "@\u200b", 1) })
	if a.kind == "claude" && b.trigger != nil {
		text = b.trigger.ReplaceAllStringFunc(text, func(m string) string { return strings.Replace(m, "@", "@\u200b", 1) })
	}
	return text
}

// isOwnAck says whether this reaction on channel/ts is one the bridge itself just put on as an ack (and forgets it).
// The same emoji added by you is a real reaction.
func (b *bridge) isOwnAck(channel, ts, reaction string) bool {
	at, ok := b.ownAcks.LoadAndDelete(channel + "/" + ts + "/" + reaction)
	return ok && time.Since(at.(time.Time)) < time.Minute
}

// engagedKey is the follow-log key for an agent's thread; Claude keeps the old key so existing state carries over.
func engagedKey(kind, channel, threadTS string) string {
	if kind == "" || kind == "claude" {
		return channel + "/" + threadTS
	}
	return kind + ":" + channel + "/" + threadTS
}

// editTarget packs the agent into the target remembered for edits ("codex/slack"); splitTarget unpacks it.
func editTarget(kind, target string) string {
	if kind == "" || kind == "claude" {
		return target
	}
	return kind + "/" + target
}

func splitTarget(t string) (kind, target string) {
	if k, rest, ok := strings.Cut(t, "/"); ok && agentDefaults[k].name != "" {
		return k, rest
	}
	return "claude", t
}
