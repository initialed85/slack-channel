package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testAgents(t *testing.T) *bridge {
	t.Helper()
	t.Setenv("SLACK_CHANNEL_AGENTS", "claude,codex")
	as, err := loadAgents()
	if err != nil {
		t.Fatal(err)
	}
	return &bridge{agents: as, engaged: newEngagedLog(t.TempDir()), followTTL: time.Hour}
}

func TestLoadAgentsDefaults(t *testing.T) {
	b := testAgents(t)
	c, x := b.agent("claude"), b.agent("codex")
	if c == nil || x == nil || b.agent("pi") != nil {
		t.Fatal("want claude and codex only")
	}
	if c.ack != "eyes" || c.look != "thinking_face" || c.prefix != replyPrefix || !c.follow || c.target != "slack" {
		t.Errorf("claude: %+v", c)
	}
	if x.ack != "brain" || x.look != "face_with_monocle" || x.prefix != ":robot_face: *Codex:* " || !x.follow {
		t.Errorf("codex: %+v", x)
	}
	t.Setenv("SLACK_CHANNEL_CODEX_FOLLOW_MODE", "explicit")
	t.Setenv("SLACK_CHANNEL_CODEX_ACK_REACTION", "robot_face")
	as, _ := loadAgents()
	if as[1].follow || as[1].ack != "robot_face" {
		t.Errorf("overrides: %+v", as[1])
	}
	t.Setenv("SLACK_CHANNEL_AGENTS", "claude,bard")
	if _, err := loadAgents(); err == nil {
		t.Error("want an error for an unknown agent")
	}
}

func TestAgentTriggers(t *testing.T) {
	b := testAgents(t)
	c, x := b.agent("claude"), b.agent("codex")
	for text, want := range map[string][2]bool{
		"@claude look":          {true, false},
		"@codex look":           {false, true},
		"@claude and @codex go": {true, true},
		"email codex@x.com":     {false, false},
	} {
		got := [2]bool{b.matchAgentTrigger(c, text) != nil, b.matchAgentTrigger(x, text) != nil}
		if got != want {
			t.Errorf("%q: got %v want %v", text, got, want)
		}
	}
	if d := b.defuse("ask @claude or @codex"); b.matchAgentTrigger(c, d) != nil || b.matchAgentTrigger(x, d) != nil {
		t.Errorf("defuse left a trigger: %q", d)
	}
}

func TestFollowIsPerAgent(t *testing.T) {
	b := testAgents(t)
	c, x := b.agent("claude"), b.agent("codex")
	b.engaged.touch(engagedKey("codex", "C1", "1.1")) // Codex replied in the thread; Claude never did
	if !b.followUp(x, "C1", "1.1", "and another thing") {
		t.Error("codex should follow its thread")
	}
	if b.followUp(c, "C1", "1.1", "and another thing") {
		t.Error("claude wasn't in that thread")
	}
	x.follow = false // explicit mode
	if b.followUp(x, "C1", "1.1", "and another thing") {
		t.Error("explicit mode never follows")
	}
	if engagedKey("claude", "C1", "1.1") != "C1/1.1" {
		t.Error("claude's follow key must stay as it was, so existing state carries over")
	}
}

func TestAgentPosts(t *testing.T) {
	b := testAgents(t)
	for _, s := range []string{replyPrefix + "hi", ":robot_face: *Codex:* hi", ":robot_face: *Claude (Ed's):* hi"} {
		if !isAgentPost(s) {
			t.Errorf("%q should count as an agent post", s)
		}
	}
	if isAgentPost("just me") {
		t.Error("plain text isn't an agent post")
	}
	if a := b.postedBy(":robot_face: *Codex:* done"); a == nil || a.kind != "codex" {
		t.Errorf("postedBy codex: %+v", a)
	}
	if b.postedBy("plain") != nil {
		t.Error("postedBy plain")
	}
	if got := stripReplyPrefix(":robot_face: *Codex:* hi"); got != "hi" {
		t.Errorf("strip: %q", got)
	}
	b.ownAcks.Store("C0TESTCH1/1.2/brain", time.Now())
	if !b.isOwnAck("C0TESTCH1", "1.2", "brain") {
		t.Error("the bridge's own ack is recognised")
	}
	if b.isOwnAck("C0TESTCH1", "1.2", "brain") || b.isOwnAck("C0TESTCH1", "9.9", "eyes") {
		t.Error("your own brain/eyes reaction is a real reaction")
	}
}

func TestEditTarget(t *testing.T) {
	if k, tg := splitTarget(editTarget("codex", "slack")); k != "codex" || tg != "slack" {
		t.Errorf("codex: %s %s", k, tg)
	}
	if k, tg := splitTarget(editTarget("claude", "my-session")); k != "claude" || tg != "my-session" {
		t.Errorf("claude: %s %s", k, tg)
	}
}

func TestReplyHowToCodex(t *testing.T) {
	out := replyHowTo("bin", "Ed", map[string]string{"channel": "C1", "ts": "1.2", "agent": "codex", "channel_name": "#x"})
	for _, want := range []string{"bin say --as codex C1 1.2", "marked as Codex", `"@codex ..."`, "bin upload --as codex C1 1.2"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestInboxPerAgent(t *testing.T) {
	dir := t.TempDir()
	quietLogs()
	for _, k := range []string{"claude", "codex"} {
		writeInbox(dir, "hi "+k, map[string]string{"channel": "C1", "ts": "1.2", "agent": k})
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	if len(paths) != 2 {
		t.Fatalf("both agents should get a file: %v", paths)
	}
	for _, p := range paths {
		meta, body, err := readInbox(p)
		if err != nil || body != "hi "+meta["agent"] {
			t.Errorf("%s: %v %q %v", p, meta, body, err)
		}
	}
}

func TestLastAddressedWins(t *testing.T) {
	b := testAgents(t)
	b.engaged.touch(engagedKey("claude", "C1", "1.1"))
	b.engaged.touch(engagedKey("codex", "C1", "1.1"))
	if a := b.lastAddressed("C1", "1.1", "so what now?"); a == nil || a.kind != "codex" {
		t.Fatalf("codex was addressed last: %+v", a)
	}
	b.engaged.touch(engagedKey("claude", "C1", "1.1"))
	if a := b.lastAddressed("C1", "1.1", "and you?"); a == nil || a.kind != "claude" {
		t.Fatalf("claude was addressed last: %+v", a)
	}
	if b.lastAddressed("C1", "9.9", "elsewhere") != nil {
		t.Error("nobody follows an unrelated thread")
	}
}

// Another agent tagging Codex into your thread with Claude must not redirect your untagged messages to Codex.
func TestAgentTaggedInDoesNotTakeOver(t *testing.T) {
	b := testAgents(t)
	b.engaged.touch(ownerKey("claude", "C1", "1.1"))
	b.engaged.touch(engagedKey("claude", "C1", "1.1"))
	b.engaged.touch(engagedKey("codex", "C1", "1.1")) // Claude tagged it, and it replied last
	if a := b.lastAddressed("C1", "1.1", "okay, done"); a == nil || a.kind != "claude" {
		t.Fatalf("you were talking to claude: %+v", a)
	}
	b.engaged.touch(ownerKey("codex", "C1", "1.1")) // now you tag it yourself
	b.engaged.touch(engagedKey("codex", "C1", "1.1"))
	if a := b.lastAddressed("C1", "1.1", "and?"); a == nil || a.kind != "codex" {
		t.Fatalf("you addressed codex last: %+v", a)
	}
}

func TestEditGoesToEveryAgent(t *testing.T) {
	b := testAgents(t)
	b.rememberDelivered("C1", "1.2", "", "@claude @codex hi", editTarget("claude", "slack"))
	b.rememberDelivered("C1", "1.2", "", "@claude @codex hi", editTarget("codex", "slack"))
	b.seen.Store(deliveredKey("C1", "1.2"), true)
	var got []string
	b.forwardEdit = func(_, _, _, _, _, _, target string) { got = append(got, target) }
	b.onEdit("C1", "1.2", "", "UME", "@claude @codex hi", "@claude @codex hello", "1.3", "test")
	if len(got) != 2 || got[0] == got[1] {
		t.Errorf("both agents should get the edit: %v", got)
	}
}

func TestApprovalWhat(t *testing.T) {
	for raw, want := range map[string]string{
		`{"command":"rm -rf build","reason":"clean"}`: "to run `rm -rf build` (clean)",
		`{"command":["git","push"]}`:                  "to run `git push`",
	} {
		if got := approvalWhat("item/commandExecution/requestApproval", []byte(raw)); got != want {
			t.Errorf("%s: %q", raw, got)
		}
	}
	if got := approvalWhat("item/fileChange/requestApproval", []byte(`{"grantRoot":"/x"}`)); got != "to change files under /x" {
		t.Errorf("%q", got)
	}
}
