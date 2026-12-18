package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

var testDir = []dirUser{
	{ID: "U024WTV89MZ", RealName: "Israel Seymour", Handle: "israel.seymour", Email: "israel.seymour@example.com"},
	{ID: "U2UPG601H", RealName: "Daniel Leone", Handle: "daniel", Email: "daniel.leone@example.com"},
	{ID: "U2UQZN90E", RealName: "Aaron Low", Handle: "aaron", Email: "aaron.low@example.com"},
	{ID: "U07RRNLT8EQ", RealName: "Edward Beech", Handle: "edward.beech", Email: "edward.beech@example.com"},
	{ID: "USAMONE01", RealName: "Sam Jones", Handle: "sjones", Email: "sam.jones@example.com"},
	{ID: "USAMTWO02", RealName: "Sam Smith", Handle: "ssmith", Email: "sam.smith@example.com"},
	{ID: "UMARYANN1", RealName: "Mary Ann Lee", Handle: "mal", Email: "mal@example.com"},
	{ID: "UOCONNOR1", RealName: "Siobhan O’Connor", Handle: "siobhan"},
	{ID: "UDANGELO1", RealName: "Marco D'Angelo", Handle: "mdangelo"},
	{ID: "UJOHNDOE1", RealName: "John Doe", Handle: "jd", Email: "jd@example.com", Display: "Johnny"},
	{ID: "U024WTV89MZ", RealName: "Israel Seymour", Handle: "israel.seymour"}, // a duplicate row is one person
}

var testReserved = map[string]bool{"claude": true, "codex": true, "pi": true, "agents": true, "everyone": true, "here": true, "channel": true}

func TestRewriteMentions(t *testing.T) {
	cases := []struct {
		name, in, want string
		problems       []string // tokens that stop the post
	}{
		// resolves
		{"full name", "@Israel Seymour can you look", "<@U024WTV89MZ> can you look", nil},
		{"full name any case", "ping @israel seymour", "ping <@U024WTV89MZ>", nil},
		{"three-word name", "@Mary Ann Lee hi", "<@UMARYANN1> hi", nil},
		{"unique first name", "@Israel, thoughts?", "<@U024WTV89MZ>, thoughts?", nil},
		{"handle", "cc @daniel", "cc <@U2UPG601H>", nil},
		{"email local part", "cc @aaron.low.", "cc <@U2UQZN90E>.", nil},
		{"display name", "@Johnny ok", "<@UJOHNDOE1> ok", nil},
		{"possessive straight", "@Israel Seymour's PR", "<@U024WTV89MZ>'s PR", nil},
		{"possessive curly", "@Israel Seymour’s PR", "<@U024WTV89MZ>’s PR", nil},
		{"possessive first name", "@Aaron’s branch", "<@U2UQZN90E>’s branch", nil},
		{"markdown around", "*@Aaron* and (@Israel)", "*<@U2UQZN90E>* and (<@U024WTV89MZ>)", nil},
		{"several", "@Aaron and @Israel Seymour", "<@U2UQZN90E> and <@U024WTV89MZ>", nil},
		{"line start", "done\n@Aaron see above", "done\n<@U2UQZN90E> see above", nil},
		{"surname not glued across lines", "@Aaron\nLow priority", "<@U2UQZN90E>\nLow priority", nil},

		{"apostrophe in a name", "@Siobhan O'Connor and @Marco D’Angelo", "<@UOCONNOR1> and <@UDANGELO1>", nil},
		{"apostrophe surname alone is checked, not cut short", "@O'Connor hi", "", []string{"O'Connor"}},
		{"apostrophe full name", "@Siobhan O'Connor's PR, @Marco D’Angelo’s claude", "<@UOCONNOR1>'s PR, <@UDANGELO1>’s claude", nil},
		{"apostrophe name possessive", "@Siobhan O’Connor’s claude", "<@UOCONNOR1>’s claude", nil},

		// the agent grammar resolves the same way: bridges only answer "<@U…>'s claude"
		{"agent possessive", "@aaron's claude hi", "<@U2UQZN90E>'s claude hi", nil},
		{"agent possessive full name curly", "@Israel Seymour’s claude, over to you", "<@U024WTV89MZ>’s claude, over to you", nil},
		{"agent possessive codex pi agents", "@Edward's codex @edward.beech's pi @Aaron’s agents", "<@U07RRNLT8EQ>'s codex <@U07RRNLT8EQ>'s pi <@U2UQZN90E>’s agents", nil},
		{"agent possessive self", "@Edward's claude, note this", "<@U07RRNLT8EQ>'s claude, note this", nil},
		{"agent possessive spaced", "@aaron 's claude", "<@U2UQZN90E> 's claude", nil},
		{"agent possessive in parens", "(@aaron's claude)", "(<@U2UQZN90E>'s claude)", nil},
		{"agent possessive unknown lower case", "@dan's claude, it's shipped", "", []string{"dan"}},
		{"agent possessive unknown", "@Nobody's claude", "", []string{"Nobody"}},
		{"agent possessive ambiguous", "@sam's claude ambiguous", "", []string{"sam"}},
		{"agent possessive in code", "`@dan's claude`", "`@dan's claude`", nil},
		{"agent possessive in code block", "```\nask @dan's claude\n```", "```\nask @dan's claude\n```", nil},
		{"agent possessive escaped", `\@dan's claude`, "@dan's claude", nil},
		{"agent possessive email", "email a@dan's claude", "email a@dan's claude", nil},
		{"agent possessive already real", "<@U2UPG601H>'s claude already", "<@U2UPG601H>'s claude already", nil},
		{"lower-case possessive, not an agent", "@dan's car", "@dan's car", nil},
		{"bare agents", "@claude @codex @pi @Claude:slack @agents", "@claude @codex @pi @Claude:slack @agents", nil},
		{"broadcasts", "@here @channel @everyone's claude @Everyone’s agents @Everyone", "@here @channel @everyone's claude @Everyone’s agents @Everyone", nil},

		// never touched
		{"inline code", "run `npm i -g @anthropic-ai/claude-code` now", "run `npm i -g @anthropic-ai/claude-code` now", nil},
		{"inline code person", "`@Israel` stays", "`@Israel` stays", nil},
		{"code block", "```\n@Override\n@Israel\n```", "```\n@Override\n@Israel\n```", nil},
		{"scoped package", "npm i @anthropic-ai/claude-code and @Types/node", "npm i @anthropic-ai/claude-code and @Types/node", nil},
		{"email", "mail israel@example.com or Aaron@Example.com", "mail israel@example.com or Aaron@Example.com", nil},
		{"url", "see https://example.com/@Israel and <https://x.io/@Aaron|link>", "see https://example.com/@Israel and <https://x.io/@Aaron|link>", nil},
		{"existing tokens", "<@U2UQZN90E> <!here> <#C123|general>", "<@U2UQZN90E> <!here> <#C123|general>", nil},
		{"lower-case unknown", "@types and @latest and @param", "@types and @latest and @param", nil},
		{"all caps", "@TODO @HEAD @AWS", "@TODO @HEAD @AWS", nil},
		{"digits", "@V2 @Node18", "@V2 @Node18", nil},
		{"colon tag", "@Foo:bar", "@Foo:bar", nil},
		{"no at", "nothing here", "nothing here", nil},

		// escape hatch
		{"escaped", `literal \@Dan and \@Israel`, "literal @Dan and @Israel", nil},
		{"escaped in code stays", "`\\@Dan`", "`\\@Dan`", nil},

		// stops the post
		{"unknown capitalised", "@Dan can you", "", []string{"Dan"}},
		{"ambiguous first name", "@Sam ping", "", []string{"Sam"}},
		{"ambiguous reported once", "@Sam and @Sam", "", []string{"Sam"}},
		{"decorator outside code", "use @Override here", "", []string{"Override"}},
		{"mixed", "@Aaron and @Dan", "", []string{"Dan"}},
	}
	for _, c := range cases {
		got, probs := rewriteMentions(c.in, testDir, nil, testReserved)
		var toks []string
		for _, p := range probs {
			toks = append(toks, p.token)
		}
		if strings.Join(toks, ",") != strings.Join(c.problems, ",") {
			t.Errorf("%s: problems %v, want %v", c.name, toks, c.problems)
			continue
		}
		if len(c.problems) == 0 && got != c.want {
			t.Errorf("%s: %q → %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestMentionProblemDetail(t *testing.T) {
	_, probs := rewriteMentions("@Sam and @Dan", testDir, nil, testReserved)
	msg := mentionError(probs)
	for _, want := range []string{"@Sam is ambiguous: Sam Jones <@USAMONE01>, Sam Smith <@USAMTWO02>", "@Dan: no one by that name; did you mean Daniel Leone <@U2UPG601H>?", `\@`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q:\n%s", want, msg)
		}
	}
	// no directory at all: a person-like name can't be checked, so it stops the post; the rest goes through
	_, probs = rewriteMentions("@Israel and @types", nil, errors.New("down"), testReserved)
	if len(probs) != 1 || probs[0].token != "Israel" || !strings.Contains(mentionError(probs), "can't check it, down") {
		t.Errorf("no directory: %+v", probs)
	}
}

func TestNeedsDirectory(t *testing.T) {
	for in, want := range map[string]bool{
		"@claude and @pi":         false,
		`\@Dan`:                   false,
		"`@Dan`":                  false,
		"mail a@b.com":            false,
		"@types":                  true, // looked up (it could be a handle); left alone if it isn't
		"@Dan":                    true,
		"ping <@U2UPG601H> @here": false,
	} {
		if got := needsDirectory(in, testReserved); got != want {
			t.Errorf("needsDirectory(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestDirectoryURL: USER_DIRECTORY_URL is fetched (only the fields we need are kept), cached, refetched on a miss,
// and served stale when it fails.
func TestDirectoryURL(t *testing.T) {
	quietLogs()
	var hits atomic.Int32
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if fail.Load() {
			http.Error(w, "nope", http.StatusBadGateway)
			return
		}
		json.NewEncoder(w).Encode([]map[string]any{
			{"slack_id": "U024WTV89MZ", "real_name": "Israel Seymour", "slack_user": "israel.seymour", "email": "israel.seymour@example.com", "ssh_public_keys": []string{"k"}},
			{"slack_id": nil, "real_name": "Not In Slack", "email": "nis@example.com"},
		})
	}))
	defer srv.Close()
	b := &bridge{stateDir: t.TempDir(), directoryURL: srv.URL, directoryTTL: time.Hour}

	got, err := b.resolveOutgoing("@Israel Seymour and @israel")
	if err != nil || got != "<@U024WTV89MZ> and <@U024WTV89MZ>" {
		t.Fatalf("resolve: %q, %v", got, err)
	}
	if got, _ := b.resolveOutgoing("@claude no lookup"); got != "@claude no lookup" || hits.Load() != 1 {
		t.Errorf("reserved-only text fetched the directory (%d hits)", hits.Load())
	}
	if _, err := b.resolveOutgoing("@Israel again"); err != nil || hits.Load() != 1 {
		t.Errorf("cached: %v, %d hits", err, hits.Load())
	}
	// "Not In Slack" has no Slack id, so it can't be mentioned
	if _, err := b.resolveOutgoing("@Not In Slack"); err == nil || !strings.Contains(err.Error(), "@Not") {
		t.Errorf("no slack id: %v", err)
	}
	// the source is down: the stale copy still resolves
	fail.Store(true)
	b.directoryTTL = time.Nanosecond
	if got, err := b.resolveOutgoing("@Israel"); err != nil || got != "<@U024WTV89MZ>" {
		t.Errorf("stale: %q, %v", got, err)
	}
	// the cache keeps only what's needed
	if c, ok := loadCache[map[string]any](directoryCachePath(b.stateDir, srv.URL), 0); !ok || len(c) != 1 || c[0]["ssh_public_keys"] != nil {
		t.Errorf("cache: %v", c)
	}
	b.mentionsOff = true
	if got, err := b.resolveOutgoing("@Dan"); err != nil || got != "@Dan" {
		t.Errorf("off: %q, %v", got, err)
	}
}

// TestOwnAgentTagDoesNotLoop: "@Edward's claude" in the bridge owner's own Claude's post now becomes the real
// "<@owner>'s claude", which is exactly what this bridge answers. The post is robot-prefixed, so it goes the
// agent-to-agent way, where an agent is never woken by its own post; no delivery, no hop, not marked handled.
func TestOwnAgentTagDoesNotLoop(t *testing.T) {
	quietLogs()
	b := testAgents(t)
	b.selfID = "U07RRNLT8EQ"
	b.names.Store("U07RRNLT8EQ", "edward.beech") // no Slack: userName reads this
	b.seenLog = newSeenLog(t.TempDir())
	b.hops = newHopLog()
	b.agentHops = 64
	b.stateDir = t.TempDir()
	b.directoryURL, b.directoryTTL = "http://127.0.0.1:0/unused", time.Hour
	saveCache(directoryCachePath(b.stateDir, b.directoryURL), testDir)
	claude, codex := b.agent("claude"), b.agent("codex")

	text, err := b.resolveOutgoing("@Edward's claude, note this for later")
	if err != nil || text != "<@U07RRNLT8EQ>'s claude, note this for later" {
		t.Fatalf("resolve: %q, %v", text, err)
	}
	posted := claude.prefix + b.defuseAs(claude, text) // what sayAs sends
	if b.matchAgentTrigger(claude, agentPrefixRe.ReplaceAllString(posted, "")) == nil {
		t.Fatal("the tag should address the owner's Claude (else this test proves nothing)")
	}
	if b.agentPostAddresses(codex, leadingTags(posted), posted) {
		t.Error("<@owner>'s claude isn't for Codex")
	}
	ts := strconv.FormatFloat(float64(time.Now().Unix())+0.5, 'f', 6, 64)
	for _, via := range []string{"rtm", "sweep"} {
		b.onMessage(&slack.MessageEvent{Msg: slack.Msg{Channel: "C1", User: b.selfID, Text: posted, Timestamp: ts}}, via)
	}
	b.onEdit("C1", ts, "", b.selfID, posted, posted+" (edited)", ts, "rtm")
	if _, seen := b.seen.Load("C1/" + ts); seen {
		t.Error("Claude's own post was delivered")
	}
	if n := b.hops.n["C1/"+ts]; n != 0 {
		t.Errorf("Claude's own post took %d hop(s)", n)
	}
}

func TestDirectoryCacheIsPerURL(t *testing.T) {
	quietLogs()
	dir := t.TempDir()
	saveCache(directoryCachePath(dir, "http://127.0.0.1:0/old"), testDir)
	b := &bridge{stateDir: dir, directoryURL: "http://127.0.0.1:0/new", directoryTTL: time.Hour}
	if _, err := b.resolveOutgoing("@Israel"); err == nil || !strings.Contains(err.Error(), "can't check it") {
		t.Errorf("a new, unreachable URL must not use the old URL's cache: %v", err)
	}
}
