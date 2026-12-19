package main

import (
	"fmt"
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

// doneReaction is an agent's "nothing more to add" (pi-team-room's 🐈): terminal, it wakes nobody.
const doneReaction = "cat2"

// isDone says whether an agent's post is nothing but the done signal: never delivered, never a hop.
func isDone(text string) bool {
	t := strings.TrimSpace(agentPrefixRe.ReplaceAllString(text, ""))
	return t == ":"+doneReaction+":" || t == "🐈"
}

type hopLog struct {
	mu    sync.Mutex
	n     map[string]int       // "ch/thread" -> agent-to-agent deliveries since the last human message
	posts map[string]string    // "ch/ts" of an agent post -> "ch/thread", so a reaction on it can stop the thread
	seen  map[string]time.Time // when posts entries were added, for pruning
	since time.Time            // only posts made after this (the daemon's start) count
	noted map[string]bool      // threads already told they're paused, until a human speaks
}

func newHopLog() *hopLog {
	return &hopLog{n: map[string]int{}, posts: map[string]string{}, seen: map[string]time.Time{}, since: time.Now(), noted: map[string]bool{}}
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
	delete(h.noted, key)
	if isStop(text) {
		h.n[key] = max
		return
	}
	delete(h.n, key)
}

// noteOnce says whether the thread still needs telling it's paused (once per pause).
func (h *hopLog) noteOnce(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.noted[key] {
		return false
	}
	h.noted[key] = true
	return true
}

// pauseNotice marks the post that wasn't passed on, and says once in the thread why the bots stopped.
func (b *bridge) pauseNotice(channel, thread, ts string, turns int) {
	api := b.client()
	if api == nil {
		return
	}
	_ = api.AddReaction(stopReaction, slack.NewRefToMessage(channel, ts))
	if b.hops != nil && !b.hops.noteOnce(channel+"/"+thread) {
		return
	}
	if err := b.say(channel, thread, fmt.Sprintf("paused after %d bot turns; reply to continue", turns)); err != nil {
		logf("pause notice: %v", err)
	}
}

// take counts one hop for the thread if any are left, and remembers which thread post belongs to.
func (h *hopLog) take(key, post string, max int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if post != "" {
		h.remember(key, post, time.Now())
	}
	if h.n[key] >= max {
		return false
	}
	h.n[key]++
	return true
}

// remember maps an agent post to its thread, so a stop reaction on it can find the thread. Caller holds h.mu.
func (h *hopLog) remember(key, post string, now time.Time) {
	for p, at := range h.seen {
		if now.Sub(at) > 24*time.Hour {
			delete(h.seen, p)
			delete(h.posts, p)
		}
	}
	h.posts[post], h.seen[post] = key, now
}

// note records any live agent post's thread, tagged or not.
func (h *hopLog) note(key, post string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remember(key, post, time.Now())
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

var leadTagRe = regexp.MustCompile(`^\s*(<@[A-Z0-9]+(?:\|[^>]*)?>\s*['\x{2019}]s\s+@?(?i:[a-z]+)|(?i:(?:<!everyone(?:\|[^>]*)?>|@?everyone)['\x{2019}]s\s+@?[a-z]+)|<@[A-Z0-9]+>|@[A-Za-z0-9._'-]+(?::[A-Za-z0-9._-]+)?)[\s,:;]*`)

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

// agentPostAddresses says whether an agent's post is for a: it leads with a's tag. A hub agent (Pi) is also woken by
// its tag anywhere in the post ("thanks Claude, and @pi can you check the logs?"), since in a busy multi-agent thread
// the others rarely lead with it. The hop cap, the :cat2: done signal and "never its own post" still apply.
func (b *bridge) agentPostAddresses(a *agent, lead, text string) bool {
	if ownerOnly(a.kind) {
		return false // only you, typing, reach it
	}
	if lead != "" && b.matchAgentTrigger(a, lead) != nil {
		return true
	}
	return onHub(a.kind) && b.matchAgentTrigger(a, agentPrefixRe.ReplaceAllString(text, "")) != nil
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
	thread := e.ThreadTimestamp
	if thread == "" {
		thread = e.Timestamp
	}
	key := e.Channel + "/" + thread
	b.hops.note(key, e.Channel+"/"+e.Timestamp) // so a stop reaction on any agent post stops its thread
	if isDone(e.Text) {
		return // "done": the end of an exchange, not a turn in it
	}
	from := b.postedBy(e.Text)
	if from == nil {
		return // a colleague's marker, or an agent that isn't configured here
	}
	var to []*agent
	lead := leadingTags(e.Text)
	for _, a := range b.agentList() {
		if a != from && b.agentPostAddresses(a, lead, e.Text) {
			to = append(to, a)
		}
	}
	if len(to) == 0 || !b.markSeen(e.Channel, e.Timestamp) {
		return
	}
	if !b.hops.take(key, e.Channel+"/"+e.Timestamp, b.agentHops) {
		logf("agent hops: %s at its cap of %d in %s; not delivering (a human message resets it)", from.kind, b.agentHops, key)
		b.pauseNotice(e.Channel, thread, e.Timestamp, b.agentHops)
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
