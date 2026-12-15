package main

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
)

// Agent-to-agent: an agent's post that @-tags another agent is delivered to it, so Claude and Codex can talk in a
// thread. Hops are capped per thread (SLACK_CHANNEL_AGENT_HOPS, consecutive agent-to-agent deliveries); any human
// message in the thread resets the count, and "stop" (or an :octagonal_sign: reaction from you on the thread root or
// one of the agents' posts) uses up what's left.

const stopReaction = "octagonal_sign"

type hopLog struct {
	mu    sync.Mutex
	n     map[string]int       // "ch/thread" -> agent-to-agent deliveries since the last human message
	posts map[string]string    // "ch/ts" of an agent post -> "ch/thread", so a reaction on it can stop the thread
	seen  map[string]time.Time // when posts entries were added, for pruning
	since time.Time            // only posts made after this (the daemon's start) count
}

func newHopLog() *hopLog {
	return &hopLog{n: map[string]int{}, posts: map[string]string{}, seen: map[string]time.Time{}, since: time.Now()}
}

// live says whether an agent post should be passed on: seen on the socket as it happened, and made since this
// daemon started. The sweep and edits replay history, and an old post must never start a new exchange.
func (h *hopLog) live(ts, via string) bool {
	if via != "rtm" {
		return false
	}
	sec, err := strconv.ParseFloat(ts, 64)
	return err == nil && time.Unix(int64(sec), 0).After(h.since.Add(-time.Second))
}

// human resets the thread's hops, or uses them all up when the message is a stop.
func (h *hopLog) human(key, text string, max int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if isStop(text) {
		h.n[key] = max
		return
	}
	delete(h.n, key)
}

// take counts one hop for the thread if any are left, and remembers which thread post belongs to.
func (h *hopLog) take(key, post string, max int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for p, at := range h.seen {
		if now.Sub(at) > 24*time.Hour {
			delete(h.seen, p)
			delete(h.posts, p)
		}
	}
	h.posts[post], h.seen[post] = key, now
	if h.n[key] >= max {
		return false
	}
	h.n[key]++
	return true
}

// stop uses up the hops of the thread that item (a thread root, or an agent post) belongs to.
func (h *hopLog) stop(item string, max int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if key, ok := h.posts[item]; ok {
		h.n[key] = max
	}
	h.n[item] = max
}

var leadTagRe = regexp.MustCompile(`^\s*(<@[A-Z0-9]+>|@[A-Za-z0-9._'-]+(?::[A-Za-z0-9._-]+)?)[\s,:;]*`)

// leadingTags is the run of @-tags an agent's post starts with (after its marker): "@codex @pi what now?" gives
// "@codex @pi". Only these address another agent; a tag mid-sentence ("you can @pi from here") doesn't.
func leadingTags(text string) string {
	rest := agentPrefixRe.ReplaceAllString(text, "")
	var tags []string
	for {
		m := leadTagRe.FindStringSubmatchIndex(rest)
		if m == nil {
			return strings.Join(tags, " ")
		}
		tags = append(tags, rest[m[2]:m[3]])
		rest = rest[m[1]:]
	}
}

func isStop(text string) bool {
	t := strings.ToLower(strings.Trim(strings.TrimSpace(text), ".!"))
	return t == "stop" || t == ":"+stopReaction+":"
}

// onAgentPost routes an agent's post to the other agents it @-tags. Untagged agent posts wake nobody.
func (b *bridge) onAgentPost(e *slack.MessageEvent, via string) {
	if b.agentHops <= 0 || b.hops == nil || !b.hops.live(e.Timestamp, via) {
		return
	}
	from := b.postedBy(e.Text)
	if from == nil {
		return // a colleague's marker, or an agent that isn't configured here
	}
	var to []*agent
	lead := leadingTags(e.Text)
	for _, a := range b.agentList() {
		if a != from && lead != "" && b.matchAgentTrigger(a, lead) != nil {
			to = append(to, a)
		}
	}
	if len(to) == 0 || !b.markSeen(e.Channel, e.Timestamp) {
		return
	}
	thread := e.ThreadTimestamp
	if thread == "" {
		thread = e.Timestamp
	}
	key := e.Channel + "/" + thread
	if !b.hops.take(key, e.Channel+"/"+e.Timestamp, b.agentHops) {
		logf("agent hops: %s at its cap of %d in %s; not delivering (a human message resets it)", from.kind, b.agentHops, key)
		if api := b.client(); api != nil {
			_ = api.AddReaction(stopReaction, slack.NewRefToMessage(e.Channel, e.Timestamp))
		}
		return
	}
	for _, a := range to {
		if b.followTTL > 0 {
			b.engaged.touch(engagedKey(a.kind, e.Channel, thread))
		}
		logf("triggered %s by %s in %s at %s (via %s)", a.kind, from.kind, e.Channel, e.Timestamp, via)
		go b.dispatchFrom(from, e.Channel, e.Timestamp, e.ThreadTimestamp, e.Text, a.target, false, a)
	}
}
