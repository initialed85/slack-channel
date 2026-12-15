package main

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestHopCap(t *testing.T) {
	h := newHopLog()
	for i := 0; i < 3; i++ {
		if !h.take("C1/1.0", "C1/1.1", 3) {
			t.Fatalf("hop %d should go", i+1)
		}
	}
	if h.take("C1/1.0", "C1/1.4", 3) {
		t.Fatal("the 4th hop is over the cap")
	}
	if !h.take("C1/2.0", "C1/2.1", 3) {
		t.Error("the cap is per thread")
	}
	h.human("C1/1.0", "ok carry on", 3)
	if !h.take("C1/1.0", "C1/1.5", 3) {
		t.Error("a human message resets the count")
	}
	h.human("C1/1.0", "Stop.", 3)
	if h.take("C1/1.0", "C1/1.6", 3) {
		t.Error(`"stop" uses up what's left`)
	}
	h.human("C1/1.0", "go again", 3)
	h.stop("C1/1.5", 3) // a reaction on one of the agents' posts
	if h.take("C1/1.0", "C1/1.7", 3) {
		t.Error("a stop reaction on an agent post stops its thread")
	}
	h.stop("C1/2.0", 3) // ... or on the thread root
	if h.take("C1/2.0", "C1/2.2", 3) {
		t.Error("a stop reaction on the root stops the thread")
	}
}

func TestDefuseAsKeepsOtherAgentsTags(t *testing.T) {
	b := testAgents(t)
	claude, codex := b.agent("claude"), b.agent("codex")
	b.agentHops = 6
	out := b.defuseAs(claude, "@codex what do you think? (I'm @claude)")
	if b.matchAgentTrigger(codex, out) == nil {
		t.Errorf("Claude's tag of Codex should survive: %q", out)
	}
	if b.matchAgentTrigger(claude, out) != nil {
		t.Errorf("Claude's own tag should be broken: %q", out)
	}
	b.agentHops = 0
	if out := b.defuseAs(claude, "@codex hi"); b.matchAgentTrigger(codex, out) != nil {
		t.Errorf("with agent-to-agent off every tag is broken: %q", out)
	}
}

func TestReplyHowToFromAgent(t *testing.T) {
	out := replyHowTo("bin", "Ed", map[string]string{"channel": "C1", "ts": "1.2", "agent": "claude", "from_agent": "codex"})
	for _, want := range []string{"This came from Codex", "NOT from Ed", "none of Ed's authority", "start with its @tag"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "treat the request as if they typed it") {
		t.Error("an agent's request must not read as Ed's own")
	}
}

func TestHubHowToFromAgent(t *testing.T) {
	out := hubHowTo("Ed", map[string]string{"channel": "C1", "ts": "1.2", "agent": "pi", "from_agent": "claude"})
	for _, want := range []string{"This came from Claude", "NOT from Ed", "start with its @tag"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestHopsOnlyLivePosts(t *testing.T) {
	h := newHopLog()
	now := strconv.FormatFloat(float64(time.Now().Unix())+0.5, 'f', 6, 64)
	old := strconv.FormatFloat(float64(time.Now().Add(-time.Hour).Unix()), 'f', 6, 64)
	if !h.live(now, "rtm") {
		t.Error("a new post on the socket is live")
	}
	if h.live(now, "sweep") || h.live(now, "rtm edit") || h.live(old, "rtm") {
		t.Error("the sweep, edits and posts from before the start must never start an exchange")
	}
}

func TestLeadingTags(t *testing.T) {
	for in, want := range map[string]string{
		":robot_face: *Claude:* @codex what do you think?":      "@codex",
		":robot_face: *Claude:* @codex, @pi: thoughts?":         "@codex @pi",
		":robot_face: *Claude:* <@U123> @codex hi":              "<@U123> @codex",
		":robot_face: *Claude:* you can @pi from here":          "",
		":robot_face: *Claude:* try `@pi say hi` in the thread": "",
	} {
		if got := leadingTags(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestCodeIsNotATag(t *testing.T) {
	b := testAgents(t)
	pi := &agent{kind: "pi", trigger: regexp.MustCompile(`(?i)(?:^|[\s(])@pi\b`)}
	for _, s := range []string{"type `@pi say hi` there", "```\n@pi say hi\n```"} {
		if b.matchAgentTrigger(pi, s) != nil {
			t.Errorf("%q: a tag in code isn't a tag", s)
		}
	}
	if b.matchAgentTrigger(pi, "@pi say hi") == nil {
		t.Error("a plain tag still is")
	}
}

func TestPauseNoticeOncePerPause(t *testing.T) {
	h := newHopLog()
	if !h.noteOnce("C1/1.0") || h.noteOnce("C1/1.0") {
		t.Fatal("tell the thread once per pause")
	}
	h.human("C1/1.0", "carry on", 64)
	if !h.noteOnce("C1/1.0") {
		t.Error("after a human speaks, the next pause is told again")
	}
}

func TestDoneSignal(t *testing.T) {
	for _, s := range []string{":robot_face: *Codex:* :cat2:", ":robot_face: *Pi:*  🐈 "} {
		if !isDone(s) {
			t.Errorf("%q is done", s)
		}
	}
	if isDone(":robot_face: *Codex:* @claude :cat2: but also this") {
		t.Error("a post with more than the signal isn't done")
	}
	if out := replyHowTo("bin", "Ed", map[string]string{"channel": "C1", "ts": "1.2", "agent": "codex"}); !strings.Contains(out, "react :cat2:") {
		t.Error("the footer should explain the done signal")
	}
	if out := hubHowTo("Ed", map[string]string{"channel": "C1", "ts": "1.2", "agent": "pi"}); !strings.Contains(out, "emoji=cat2") {
		t.Error("the hub footer should explain the done signal")
	}
}

func TestStopOnUntaggedAgentPost(t *testing.T) {
	h := newHopLog()
	h.note("C1/1.0", "C1/1.3") // an untagged agent reply: no hop, but its thread is known
	h.stop("C1/1.3", 64)
	if h.take("C1/1.0", "C1/1.4", 64) {
		t.Error("a stop reaction on an untagged agent post stops its thread")
	}
}

func TestEveryones(t *testing.T) {
	b := testAgents(t)
	claude, codex := b.agent("claude"), b.agent("codex")
	for _, s := range []string{"everyone's claude, who's on call?", "EVERYONE’S CLAUDE hi", "(everyone's @claude) ping"} {
		if b.matchAgentTrigger(claude, s) == nil {
			t.Errorf("%q should reach claude", s)
		}
		if b.matchAgentTrigger(codex, s) != nil {
			t.Errorf("%q isn't for codex", s)
		}
	}
	if b.matchAgentTrigger(codex, "everyone's codex: thoughts?") == nil {
		t.Error("everyone's codex reaches codex")
	}
	if b.matchAgentTrigger(claude, "try `everyone's claude` sometime") != nil {
		t.Error("not inside code")
	}
	if got := leadingTags(":robot_face: *Codex:* everyone's claude, any objections?"); got == "" || b.matchAgentTrigger(claude, got) == nil {
		t.Errorf("an agent post can start with everyone's claude: %q", got)
	}
	for _, s := range []string{"everyone's agents: roll call", "@everyone's agents roll call", "<!everyone>'s agents roll call", "<!everyone|@everyone>’s claude hi"} {
		if b.matchAgentTrigger(claude, s) == nil {
			t.Errorf("%q should reach claude", s)
		}
	}
	if b.matchAgentTrigger(codex, "@everyone's agents, roll call") == nil {
		t.Error("everyone's agents reaches codex too")
	}
	if b.matchAgentTrigger(claude, "everyone's lunch is here") != nil {
		t.Error("only agent kinds")
	}
	for _, post := range []string{":robot_face: *Codex:* @everyone's agents, done?", ":robot_face: *Codex:* <!everyone>'s claude hi"} {
		if got := leadingTags(post); b.matchAgentTrigger(claude, got) == nil {
			t.Errorf("%q: leading tag %q should reach claude", post, got)
		}
	}
	if got := leadingTags(":robot_face: *Codex:* I asked everyone's claude earlier"); got != "" {
		t.Errorf("mid-sentence doesn't hop: %q", got)
	}
}

func TestOwnersAgents(t *testing.T) {
	b := testAgents(t)
	b.selfID = "U0OWNER01"
	b.names.Store("U0OWNER01", "ed")
	b.names.Store("U0OTHER01", "aaron")
	claude, codex := b.agent("claude"), b.agent("codex")
	for _, s := range []string{"<@U0OWNER01>'s agents, roll call", "<@U0OWNER01|ed>’s Agents hi"} {
		if b.matchAgentTrigger(claude, s) == nil || b.matchAgentTrigger(codex, s) == nil {
			t.Errorf("%q should reach claude and codex", s)
		}
	}
	if b.matchAgentTrigger(codex, "<@U0OWNER01>'s codex?") == nil || b.matchAgentTrigger(claude, "<@U0OWNER01>'s codex?") != nil {
		t.Error("<@you>'s codex reaches codex only")
	}
	if b.matchAgentTrigger(claude, "<@U0OTHER01>'s agents hi") != nil {
		t.Error("someone else's agents are their bridge's business")
	}
	if b.matchAgentTrigger(claude, "`<@U0OWNER01>'s agents`") != nil {
		t.Error("not inside code")
	}
	if got := leadingTags(":robot_face: *Codex:* <@U0OWNER01>'s Agents: done?"); b.matchAgentTrigger(claude, got) == nil {
		t.Errorf("case doesn't matter in a hop: %q", got)
	}
	got := leadingTags(":robot_face: *Codex:* <@U0OWNER01>'s agents: done?")
	if b.matchAgentTrigger(claude, got) == nil {
		t.Errorf("an agent post can lead with it: %q", got)
	}
}
