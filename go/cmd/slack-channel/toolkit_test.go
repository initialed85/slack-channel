package main

import (
	"testing"
	"time"
)

func TestParseWhen(t *testing.T) {
	loc := time.FixedZone("AWST", 8*3600)
	now := time.Date(2026, 12, 15, 14, 30, 0, 0, loc)
	for in, want := range map[string]time.Time{
		"2026-12-01":       time.Date(2026, 12, 1, 0, 0, 0, 0, loc),
		"2026-12-01T09:15": time.Date(2026, 12, 1, 9, 15, 0, 0, loc),
		"7d":               now.Add(-7 * 24 * time.Hour),
		"36h":              now.Add(-36 * time.Hour),
		"2w":               now.Add(-14 * 24 * time.Hour),
		"today":            time.Date(2026, 12, 15, 0, 0, 0, 0, loc),
		"yesterday":        time.Date(2026, 12, 14, 0, 0, 0, 0, loc),
	} {
		got, err := parseWhen(in, now)
		if err != nil || got != toTS(want) {
			t.Errorf("parseWhen(%q) = %q, %v; want %q", in, got, err, toTS(want))
		}
	}
	if got, _ := parseWhen("1765780000.123456", now); got != "1765780000.123456" {
		t.Errorf("ts passthrough: %q", got)
	}
	if _, err := parseWhen("last tuesday", now); err == nil {
		t.Error("want an error for nonsense")
	}
}

func TestParseHistoryArgs(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	o, err := parseHistoryArgs([]string{"500", "--after", "2026-12-01", "--before=2026-12-08"}, now)
	if err != nil || o.limit != 500 || o.after != toTS(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || o.before == "" || o.all {
		t.Errorf("got %+v, %v", o, err)
	}
	o, err = parseHistoryArgs([]string{"--all"}, now)
	if err != nil || !o.all || o.limit != 50 || o.files {
		t.Errorf("got %+v, %v", o, err)
	}
	o, err = parseHistoryArgs([]string{"--files"}, now)
	if err != nil || !o.files {
		t.Errorf("got %+v, %v", o, err)
	}
	if _, err := parseHistoryArgs([]string{"--before"}, now); err == nil {
		t.Error("want an error for a flag with no value")
	}
	if _, err := parseHistoryArgs([]string{"lots"}, now); err == nil {
		t.Error("want an error for a non-number limit")
	}
}

func TestRankUsers(t *testing.T) {
	all := []userEntry{
		{ID: "U1", Handle: "edward.beech", Display: "Ed", RealName: "Edward Beech", Email: "ed@example.com"},
		{ID: "U2", Handle: "eddie", Display: "", RealName: "Eddie Smith"},
		{ID: "U3", Handle: "dan", Display: "Dan", RealName: "Daniel Jones"},
		{ID: "U4", Handle: "ed-old", Display: "Ed", RealName: "Ed Old", Deleted: true},
		{ID: "B1", Handle: "edbot", RealName: "Ed Bot", Bot: true},
	}
	if h := rankUsers(all, "@ed"); len(h) == 0 || h[0].ID != "U1" {
		t.Errorf("@ed: %+v", h)
	}
	if h := rankUsers(all, "ed@example.com"); len(h) == 0 || h[0].ID != "U1" {
		t.Errorf("email: %+v", h)
	}
	if h := rankUsers(all, "jones"); len(h) != 1 || h[0].ID != "U3" {
		t.Errorf("surname: %+v", h)
	}
	if h := rankUsers(all, "zzz"); len(h) != 0 {
		t.Errorf("zzz: %+v", h)
	}
}

func TestRankChannels(t *testing.T) {
	all := []channelEntry{
		{ID: "C1", Name: "ops-alerts", Member: true},
		{ID: "C2", Name: "ops", Member: false},
		{ID: "C3", Name: "devops", Member: true},
		{ID: "C4", Name: "random", Member: true},
	}
	h := rankChannels(all, "ops")
	if len(h) != 3 || h[0].ID != "C2" || h[1].ID != "C1" || h[2].ID != "C3" {
		t.Errorf("ops: %+v", h)
	}
}

func TestParseSearchArgs(t *testing.T) {
	o, err := parseSearchArgs([]string{"deploy", "failed", "--in", "#ops", "--from=@ed", "--after", "7d", "--limit", "5"})
	if err != nil || o.query != "deploy failed" || o.in != "#ops" || o.from != "@ed" || o.after != "7d" || o.limit != 5 {
		t.Errorf("got %+v, %v", o, err)
	}
}

func TestSearchDay(t *testing.T) {
	loc := time.FixedZone("AWST", 8*3600)
	ts := toTS(time.Date(2026, 12, 14, 3, 13, 0, 0, loc))
	// Slack's after:/before: exclude the named day, so widen by one and filter on the exact ts afterwards
	if got := searchDay(ts, "after", loc); got != "2026-12-13" {
		t.Errorf("after: %s", got)
	}
	if got := searchDay(ts, "before", loc); got != "2026-12-15" {
		t.Errorf("before: %s", got)
	}
	if !tsLess("1797300000.000001", "1797300000.000002") || tsLess("1797300001.0", "1797300000.9") {
		t.Error("tsLess")
	}
}

func TestExactUser(t *testing.T) {
	us := []userEntry{
		{ID: "U1", Handle: "edward.beech", Display: "Edward", RealName: "Edward Beech", Email: "ed@example.com"},
		{ID: "U2", Handle: "edwardo", RealName: "Edwardo X"},
		{ID: "U3", Handle: "old", RealName: "Edward Beech", Deleted: true},
	}
	for _, q := range []string{"Edward Beech", "@edward.beech", "ED@example.com", "edward"} {
		if u, ok := exactUser(us, q); !ok || u.ID != "U1" {
			t.Errorf("%q: %+v %v", q, u, ok)
		}
	}
	if _, ok := exactUser(us, "edw"); ok {
		t.Error("a prefix isn't exact")
	}
}
