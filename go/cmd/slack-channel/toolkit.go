package main

// The read-side toolkit: paged channel history, channel and user lookup by name, and message search.
// Each is both a CLI verb (runCLI) and an MCP tool (runMCP).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/slack-go/slack"
)

// lookupTTL is how long the channel and user lists are cached on disk before being refetched.
const lookupTTL = 24 * time.Hour

// maxHistory caps how many messages one history call will pull, even with --all.
const maxHistory = 20000

// withRetry runs fn, waiting out Slack's rate limits (paging a big channel or the user list hits them).
func withRetry(fn func() error) error {
	for i := 0; ; i++ {
		err := fn()
		var rl *slack.RateLimitedError
		if err == nil || !errors.As(err, &rl) || i >= 5 {
			return err
		}
		time.Sleep(rl.RetryAfter + time.Second)
	}
}

// ---- time arguments --------------------------------------------------------------------------------

var tsRe = regexp.MustCompile(`^\d{9,10}(\.\d+)?$`)
var relRe = regexp.MustCompile(`^(\d+)([mhdw])$`)

// parseWhen turns a Slack ts, a date/time (local), or a relative age ("36h", "7d", "2w") into a Slack ts.
func parseWhen(s string, now time.Time) (string, error) {
	s = strings.TrimSpace(s)
	if tsRe.MatchString(s) {
		return s, nil
	}
	if m := relRe.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[2]]
		return toTS(now.Add(-time.Duration(n) * unit)), nil
	}
	switch strings.ToLower(s) {
	case "today":
		y, mo, d := now.Date()
		return toTS(time.Date(y, mo, d, 0, 0, 0, 0, now.Location())), nil
	case "yesterday":
		y, mo, d := now.AddDate(0, 0, -1).Date()
		return toTS(time.Date(y, mo, d, 0, 0, 0, 0, now.Location())), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			return toTS(t), nil
		}
	}
	return "", fmt.Errorf("can't read %q as a time (want a Slack ts, 2026-12-01, 2026-12-01T15:04, today, yesterday, or an age like 36h/7d/2w)", s)
}

func toTS(t time.Time) string { return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000) }

// ---- history ---------------------------------------------------------------------------------------

type historyOpts struct {
	limit  int    // most messages to return; 0 with all
	after  string // ts, exclusive lower bound ("" = none)
	before string // ts, exclusive upper bound ("" = now)
	all    bool   // everything in range (capped at maxHistory)
	files  bool   // download attachments (off: just list them, so --all on a busy channel doesn't pull GBs)
}

// history pages conversations.history until the limit or the range is met and returns messages oldest first.
// With only --after (no --before) you get the first messages after that point; otherwise the latest ones.
// truncated says maxHistory cut the range short (the caller must say so: the result isn't the whole range).
func (b *bridge) history(channel string, o historyOpts) (msgs []slack.Message, truncated bool, err error) {
	want := o.limit
	if o.all || want <= 0 {
		want = maxHistory
	}
	if o.after != "" && o.before == "" {
		// conversations.history is always newest-first, so "the first N after X" walks forward in time windows,
		// each fetched whole, until it has N: paging back from now would never reach X on a busy channel
		lo := slackTime(o.after)
		span := 24 * time.Hour
		for len(msgs) < want && lo.Before(time.Now()) {
			hi := lo.Add(span)
			page, more, err := b.historyRange(channel, toTS(lo), toTS(hi), maxHistory-len(msgs))
			if err != nil {
				return nil, false, err
			}
			if more && span > time.Minute {
				// overfull: historyRange kept this window's newest, not its earliest. Narrow it and fetch again
				span /= 8
				continue
			}
			msgs = append(msgs, page...)
			if more { // even a minute holds more than the cap allows
				truncated = true
				break
			}
			lo = hi
			if len(page) < want/4 {
				span *= 4 // quiet stretch: take bigger steps
			}
		}
		msgs = sortDedupe(msgs)
		if len(msgs) > want {
			msgs = msgs[:want]
			truncated = truncated || o.all
		} else if o.all && len(msgs) >= maxHistory {
			truncated = true
		}
		return msgs, truncated, nil
	}
	msgs, more, err := b.historyRange(channel, o.after, o.before, want)
	if err != nil {
		return nil, false, err
	}
	return sortDedupe(msgs), more && o.all, nil
}

// historyRange pages conversations.history over (oldest, latest), newest first, up to n messages. more says there
// were more than n in the range.
func (b *bridge) historyRange(channel, oldest, latest string, n int) ([]slack.Message, bool, error) {
	api := b.client()
	var msgs []slack.Message
	cursor := ""
	for {
		var h *slack.GetConversationHistoryResponse
		err := withRetry(func() (err error) {
			h, err = api.GetConversationHistory(&slack.GetConversationHistoryParameters{
				ChannelID: channel, Oldest: oldest, Latest: latest, Limit: min(200, max(n-len(msgs), 1)), Cursor: cursor,
			})
			return err
		})
		if err != nil {
			return nil, false, err
		}
		msgs = append(msgs, h.Messages...)
		cursor = h.ResponseMetaData.NextCursor
		if !h.HasMore || cursor == "" {
			return msgs, false, nil
		}
		if len(msgs) >= n {
			return msgs[:n], true, nil
		}
	}
}

func truncationNote(n int) string {
	return fmt.Sprintf("(truncated at %d messages: the range holds more; narrow it with --after/--before)", n)
}

// parseHistoryArgs reads "[limit] [--before X] [--after X] [--all]" (after the channel).
func parseHistoryArgs(args []string, now time.Time) (historyOpts, error) {
	o := historyOpts{limit: 50}
	for i := 0; i < len(args); i++ {
		a := args[i]
		flag, val, hasVal := strings.Cut(a, "=")
		switch flag {
		case "--all", "-a":
			o.all = true
		case "--files":
			o.files = true
		case "--before", "--after", "--limit", "-n":
			if !hasVal {
				if i+1 >= len(args) {
					return o, fmt.Errorf("%s needs a value", flag)
				}
				i++
				val = args[i]
			}
			if flag == "--limit" || flag == "-n" {
				n, err := strconv.Atoi(val)
				if err != nil {
					return o, fmt.Errorf("limit %q isn't a number", val)
				}
				o.limit = n
				continue
			}
			ts, err := parseWhen(val, now)
			if err != nil {
				return o, err
			}
			if flag == "--before" {
				o.before = ts
			} else {
				o.after = ts
			}
		default:
			n, err := strconv.Atoi(a)
			if err != nil {
				return o, fmt.Errorf("unexpected argument %q (want [limit] [--before X] [--after X] [--all] [--files])", a)
			}
			o.limit = n
		}
	}
	return o, nil
}

// ---- channels --------------------------------------------------------------------------------------

type channelEntry struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"` // public, private, mpim, im
	User    string `json:"user,omitempty"`
	Member  bool   `json:"member"`
	Archive bool   `json:"archived,omitempty"`
}

type lookupCache[T any] struct {
	Fetched time.Time `json:"fetched"`
	Items   []T       `json:"items"`
}

// loadCache reads a cached list no older than maxAge (0: any age, for falling back when Slack can't be reached).
func loadCache[T any](path string, maxAge time.Duration) ([]T, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var c lookupCache[T]
	if json.Unmarshal(raw, &c) != nil || (maxAge > 0 && time.Since(c.Fetched) > maxAge) {
		return nil, false
	}
	return c.Items, true
}

func saveCache[T any](path string, items []T) {
	raw, _ := json.Marshal(lookupCache[T]{Fetched: time.Now(), Items: items})
	tmp := path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// channels lists the conversations you're in (public, private, group DMs) plus the public ones you aren't,
// cached for a day under the state dir. refresh skips the cache.
func (b *bridge) channels(refresh bool) ([]channelEntry, error) {
	path := filepath.Join(b.stateDir, "channels.json")
	if !refresh {
		if c, ok := loadCache[channelEntry](path, lookupTTL); ok {
			return c, nil
		}
	}
	out, err := b.fetchChannels()
	if err != nil {
		if c, ok := loadCache[channelEntry](path, 0); ok {
			logf("channel list: %v; using the cached copy", err)
			return c, nil
		}
		return nil, err
	}
	saveCache(path, out)
	return out, nil
}

func (b *bridge) fetchChannels() ([]channelEntry, error) {
	api := b.client()
	seen := map[string]bool{}
	var out []channelEntry
	add := func(c slack.Channel, member bool) {
		if seen[c.ID] {
			return
		}
		seen[c.ID] = true
		e := channelEntry{ID: c.ID, Name: c.Name, Member: member, Archive: c.IsArchived, Kind: "public"}
		switch {
		case c.IsIM:
			e.Kind, e.User = "im", c.User
		case c.IsMpIM:
			e.Kind = "mpim"
		case c.IsPrivate || c.IsGroup:
			e.Kind = "private"
		}
		out = append(out, e)
	}
	cursor := ""
	for {
		var page []slack.Channel
		err := withRetry(func() (err error) {
			page, cursor, err = api.GetConversationsForUser(&slack.GetConversationsForUserParameters{
				Types: []string{"public_channel", "private_channel", "mpim"}, Limit: 200, Cursor: cursor, ExcludeArchived: true,
			})
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("users.conversations: %w", err)
		}
		for _, c := range page {
			add(c, true)
		}
		if cursor == "" {
			break
		}
	}
	for {
		var page []slack.Channel
		err := withRetry(func() (err error) {
			page, cursor, err = api.GetConversations(&slack.GetConversationsParameters{
				Types: []string{"public_channel"}, Limit: 1000, Cursor: cursor, ExcludeArchived: true,
			})
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("conversations.list: %w", err)
		}
		for _, c := range page {
			add(c, c.IsMember)
		}
		if cursor == "" {
			break
		}
	}
	return out, nil
}

// findChannels matches a name ("#ops", "ops", a partial "op") against the channel list: exact names first,
// then prefixes, then substrings; channels you're in before ones you aren't.
func (b *bridge) findChannels(name string) ([]channelEntry, error) {
	q := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "#"))
	if q == "" {
		return nil, fmt.Errorf("no channel name given")
	}
	try := func(refresh bool) ([]channelEntry, error) {
		all, err := b.channels(refresh)
		if err != nil {
			return nil, err
		}
		return rankChannels(all, q), nil
	}
	hits, err := try(false)
	if err == nil && len(hits) == 0 {
		hits, err = try(true) // new channel since the cache was written?
	}
	return hits, err
}

func rankChannels(all []channelEntry, q string) []channelEntry {
	score := func(c channelEntry) int {
		n := strings.ToLower(c.Name)
		s := 0
		switch {
		case c.ID == strings.ToUpper(q) || n == q:
			s = 3
		case strings.HasPrefix(n, q):
			s = 2
		case strings.Contains(n, q):
			s = 1
		default:
			return 0
		}
		s *= 2
		if c.Member {
			s++
		}
		return s
	}
	var hits []channelEntry
	for _, c := range all {
		if score(c) > 0 {
			hits = append(hits, c)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		si, sj := score(hits[i]), score(hits[j])
		if si != sj {
			return si > sj
		}
		return hits[i].Name < hits[j].Name
	})
	return hits
}

var convIDRe = regexp.MustCompile(`^[CDG][A-Z0-9]{6,}$`)
var userIDRe = regexp.MustCompile(`^[UW][A-Z0-9]{6,}$`)

// resolveChannel accepts a conversation id, "#name", a user id or "@user" (your DM with them), or a bare name:
// an exact channel name wins over an exact user name or email, then a lone fuzzy match of either.
func (b *bridge) resolveChannel(arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	switch {
	case convIDRe.MatchString(arg):
		return arg, nil
	case userIDRe.MatchString(arg) || strings.HasPrefix(arg, "@"):
		uid, err := b.resolveUser(arg)
		if err != nil {
			return "", err
		}
		return b.dmWith(uid)
	}
	// a bare name: an exact channel name, then an exact user (handle, display/real name, email: your DM),
	// then a channel or user that's the only fuzzy match. "#name" is always a channel.
	isChan := strings.HasPrefix(arg, "#")
	name := strings.ToLower(strings.TrimPrefix(arg, "#"))
	hits, err := b.findChannels(arg)
	if err != nil {
		return "", err
	}
	if len(hits) > 0 && strings.ToLower(hits[0].Name) == name {
		return hits[0].ID, nil
	}
	if !isChan {
		users, err := b.findUsers(arg)
		if err != nil {
			return "", err
		}
		if u, ok := exactUser(users, arg); ok {
			return b.dmWith(u.ID)
		}
		switch {
		case len(hits) == 1 && len(users) == 0:
			return hits[0].ID, nil
		case len(hits) == 0 && len(users) == 1:
			return b.dmWith(users[0].ID)
		case len(hits) == 0 && len(users) == 0:
			return "", fmt.Errorf("no channel or user matches %q", arg)
		}
		var names []string
		if len(hits) > 0 {
			names = append(names, channelNames(hits, 4))
		}
		for i, u := range users {
			if i == 4 {
				names = append(names, fmt.Sprintf("and %d more users", len(users)-4))
				break
			}
			names = append(names, fmt.Sprintf("@%s (%s)", u.Handle, userLabel(u)))
		}
		return "", fmt.Errorf("%q is ambiguous: %s", arg, strings.Join(names, ", "))
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("no channel matches %q", arg)
	}
	if len(hits) == 1 {
		return hits[0].ID, nil
	}
	return "", fmt.Errorf("%q is ambiguous: %s", arg, channelNames(hits, 6))
}

func (b *bridge) dmWith(uid string) (string, error) {
	im, _, _, err := b.client().OpenConversation(&slack.OpenConversationParameters{Users: []string{uid}, ReturnIM: true})
	if err != nil {
		return "", fmt.Errorf("open DM with %s: %w", uid, err)
	}
	return im.ID, nil
}

// exactUser picks the one active user whose handle, display name, real name or email is exactly q.
func exactUser(users []userEntry, q string) (userEntry, bool) {
	q = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(q), "@"))
	var exact []userEntry
	for _, u := range users {
		for _, f := range []string{u.Handle, u.Display, u.RealName, u.Email} {
			if f != "" && strings.ToLower(f) == q && !u.Deleted {
				exact = append(exact, u)
				break
			}
		}
	}
	if len(exact) == 1 {
		return exact[0], true
	}
	return userEntry{}, false
}

func channelNames(cs []channelEntry, n int) string {
	var s []string
	for i, c := range cs {
		if i == n {
			s = append(s, fmt.Sprintf("and %d more", len(cs)-n))
			break
		}
		s = append(s, "#"+c.Name)
	}
	return strings.Join(s, ", ")
}

// ---- users -----------------------------------------------------------------------------------------

type userEntry struct {
	ID       string `json:"id"`
	Handle   string `json:"handle"`
	Display  string `json:"display"`
	RealName string `json:"real_name"`
	Email    string `json:"email,omitempty"`
	Bot      bool   `json:"bot,omitempty"`
	Deleted  bool   `json:"deleted,omitempty"`
}

func (b *bridge) users(refresh bool) ([]userEntry, error) {
	path := filepath.Join(b.stateDir, "users.json")
	if !refresh {
		if c, ok := loadCache[userEntry](path, lookupTTL); ok {
			return c, nil
		}
	}
	us, err := b.client().GetUsers(slack.GetUsersOptionLimit(1000))
	if err != nil {
		if c, ok := loadCache[userEntry](path, 0); ok {
			logf("user list: %v; using the cached copy", err)
			return c, nil
		}
		return nil, fmt.Errorf("users.list: %w", err)
	}
	out := make([]userEntry, 0, len(us))
	for _, u := range us {
		out = append(out, userEntry{
			ID: u.ID, Handle: u.Name, Display: u.Profile.DisplayName, RealName: u.RealName,
			Email: u.Profile.Email, Bot: u.IsBot, Deleted: u.Deleted,
		})
	}
	saveCache(path, out)
	return out, nil
}

// rankUsers scores a query against id, email, handle, display and real name: exact matches first, then
// prefixes (of the whole name or any word in it), then substrings. Deactivated accounts and bots sink.
func rankUsers(all []userEntry, query string) []userEntry {
	q := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	if q == "" {
		return nil
	}
	score := func(u userEntry) int {
		best := 0
		if strings.ToLower(u.ID) == q || (u.Email != "" && strings.ToLower(u.Email) == q) {
			best = 4
		}
		for _, f := range []string{u.Handle, u.Display, u.RealName} {
			f = strings.ToLower(f)
			if f == "" {
				continue
			}
			s := 0
			switch {
			case f == q:
				s = 3
			case strings.HasPrefix(f, q):
				s = 2
			case strings.Contains(f, q):
				s = 1
			}
			for _, w := range strings.FieldsFunc(f, func(r rune) bool { return r == ' ' || r == '.' || r == '_' || r == '-' }) {
				if strings.HasPrefix(w, q) && s < 2 {
					s = 2
				}
			}
			best = max(best, s)
		}
		if best == 0 {
			return 0
		}
		best *= 4
		if !u.Deleted {
			best += 2
		}
		if !u.Bot {
			best++
		}
		return best
	}
	var hits []userEntry
	for _, u := range all {
		if score(u) > 0 {
			hits = append(hits, u)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return score(hits[i]) > score(hits[j]) })
	return hits
}

func (b *bridge) findUsers(query string) ([]userEntry, error) {
	all, err := b.users(false)
	if err != nil {
		return nil, err
	}
	hits := rankUsers(all, query)
	if len(hits) == 0 {
		if all, err = b.users(true); err != nil {
			return nil, err
		}
		hits = rankUsers(all, query)
	}
	return hits, nil
}

// resolveUser accepts a user id, "@handle", a name or an email and returns one user id, or says it's ambiguous.
func (b *bridge) resolveUser(arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if userIDRe.MatchString(arg) {
		return arg, nil
	}
	if m := mentionRe.FindStringSubmatch(arg); m != nil {
		return m[1], nil
	}
	hits, err := b.findUsers(arg)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("no user matches %q", arg)
	}
	// an exact hit on handle/display/real name/email wins outright; otherwise it has to be the only one
	q := strings.ToLower(strings.TrimPrefix(arg, "@"))
	var exact []userEntry
	for _, u := range hits {
		for _, f := range []string{u.Handle, u.Display, u.RealName, u.Email} {
			if f != "" && strings.ToLower(f) == q && !u.Deleted {
				exact = append(exact, u)
				break
			}
		}
	}
	if len(exact) == 1 {
		return exact[0].ID, nil
	}
	if len(exact) == 0 && len(hits) == 1 {
		return hits[0].ID, nil
	}
	if len(exact) > 1 {
		hits = exact
	}
	var names []string
	for i, u := range hits {
		if i == 6 {
			names = append(names, fmt.Sprintf("and %d more", len(hits)-6))
			break
		}
		names = append(names, fmt.Sprintf("%s (%s)", userLabel(u), u.ID))
	}
	return "", fmt.Errorf("%q is ambiguous: %s", arg, strings.Join(names, ", "))
}

func userLabel(u userEntry) string {
	if u.Display != "" {
		return u.Display
	}
	if u.RealName != "" {
		return u.RealName
	}
	return u.Handle
}

func formatUsers(us []userEntry, n int) string {
	var sb strings.Builder
	for i, u := range us {
		if i == n {
			fmt.Fprintf(&sb, "(%d more)\n", len(us)-n)
			break
		}
		flags := ""
		if u.Bot {
			flags += " bot"
		}
		if u.Deleted {
			flags += " deactivated"
		}
		fmt.Fprintf(&sb, "%s\t@%s\t%s\t%s\t%s%s\n", u.ID, u.Handle, u.Display, u.RealName, u.Email, flags)
	}
	return sb.String()
}

func formatChannels(cs []channelEntry, n int) string {
	var sb strings.Builder
	for i, c := range cs {
		if i == n {
			fmt.Fprintf(&sb, "(%d more)\n", len(cs)-n)
			break
		}
		member := ""
		if !c.Member {
			member = "\tnot a member"
		}
		fmt.Fprintf(&sb, "%s\t#%s\t%s%s\n", c.ID, c.Name, c.Kind, member)
	}
	return sb.String()
}

// ---- search ----------------------------------------------------------------------------------------

type searchOpts struct {
	query  string
	in     string // channel, as given ("#ops", an id)
	from   string // user, as given ("@ed", a name, an id)
	after  string // a date Slack's search understands (YYYY-MM-DD)
	before string
	limit  int
	files  fileMode // how matches' attachments show: listed (the CLI), or marked for a hub agent
}

func parseSearchArgs(args []string) (searchOpts, error) {
	o := searchOpts{limit: 20}
	var words []string
	for i := 0; i < len(args); i++ {
		flag, val, hasVal := strings.Cut(args[i], "=")
		switch flag {
		case "--in", "--from", "--after", "--before", "--limit", "-n":
			if !hasVal {
				if i+1 >= len(args) {
					return o, fmt.Errorf("%s needs a value", flag)
				}
				i++
				val = args[i]
			}
			switch flag {
			case "--in":
				o.in = val
			case "--from":
				o.from = val
			case "--after":
				o.after = val
			case "--before":
				o.before = val
			default:
				n, err := strconv.Atoi(val)
				if err != nil {
					return o, fmt.Errorf("limit %q isn't a number", val)
				}
				o.limit = n
			}
		default:
			words = append(words, args[i])
		}
	}
	o.query = strings.Join(words, " ")
	return o, nil
}

// searchDay widens a bound to the day modifier search understands. Slack's after:/before: exclude the day
// named, so after: takes the day before and before: the day after; results are then cut to the exact ts.
func searchDay(ts string, mod string, loc *time.Location) string {
	t := slackTime(ts).In(loc)
	if mod == "after" {
		t = t.AddDate(0, 0, -1)
	} else {
		t = t.AddDate(0, 0, 1)
	}
	return t.Format("2006-01-02")
}

func tsLess(a, b string) bool {
	x, _ := strconv.ParseFloat(a, 64)
	y, _ := strconv.ParseFloat(b, 64)
	return x < y
}

// buildSearchQuery resolves --in/--from to ids and adds Slack's search modifiers; it returns the exact
// after/before bounds as ts ("" for none) for search to filter on.
func (b *bridge) buildSearchQuery(o searchOpts, now time.Time) (query, afterTS, beforeTS string, err error) {
	q := []string{}
	if o.query != "" {
		q = append(q, o.query)
	}
	if o.in != "" {
		id, err := b.resolveChannel(o.in)
		if err != nil {
			return "", "", "", err
		}
		q = append(q, "in:<#"+id+">")
	}
	if o.from != "" {
		id, err := b.resolveUser(o.from)
		if err != nil {
			return "", "", "", err
		}
		q = append(q, "from:<@"+id+">")
	}
	if o.after != "" {
		if afterTS, err = parseWhen(o.after, now); err != nil {
			return "", "", "", err
		}
		q = append(q, "after:"+searchDay(afterTS, "after", now.Location()))
	}
	if o.before != "" {
		if beforeTS, err = parseWhen(o.before, now); err != nil {
			return "", "", "", err
		}
		q = append(q, "before:"+searchDay(beforeTS, "before", now.Location()))
	}
	if len(q) == 0 {
		return "", "", "", fmt.Errorf("nothing to search for")
	}
	return strings.Join(q, " "), afterTS, beforeTS, nil
}

// search runs search.messages, newest first, paging until limit.
func (b *bridge) search(o searchOpts) (string, error) {
	query, afterTS, beforeTS, err := b.buildSearchQuery(o, time.Now())
	if err != nil {
		return "", err
	}
	limit := max(o.limit, 1)
	var sb strings.Builder
	got := 0
	for page := 1; got < limit; page++ {
		var res *searchResult
		err := withRetry(func() (err error) {
			res, err = b.searchMessages(query, min(100, limit), page)
			return err
		})
		if err != nil {
			return sb.String(), fmt.Errorf("search %q: %w", query, err)
		}
		if page == 1 {
			fmt.Fprintf(&sb, "# up to %d matches for %s (cut to the exact --after/--before times)\n", res.Total, query)
		}
		done := false
		for _, m := range res.Matches {
			if got == limit {
				break
			}
			if beforeTS != "" && !tsLess(m.Timestamp, beforeTS) {
				continue
			}
			if afterTS != "" && !tsLess(afterTS, m.Timestamp) {
				done = true // newest first: everything after this is older still
				break
			}
			got++
			who := b.userName(m.User)
			if m.User == "" {
				who = m.Username
			}
			where := "#" + m.Channel.Name
			if m.Channel.Name == "" || strings.HasPrefix(m.Channel.ID, "D") {
				where = m.Channel.ID
			}
			fmt.Fprintf(&sb, "\n%s\n[%s] %s %s ts=%s %s: %s\n", m.Permalink, slackTime(m.Timestamp).Local().Format("Mon 2 Jan 2006 15:04"),
				where, m.Channel.ID, m.Timestamp, who, b.resolveMentions(shownText(m.Text)))
			for _, f := range m.Files {
				sb.WriteString(b.attachmentLine(f, o.files, "not downloaded; read the message with --files / files=true to get it"))
			}
		}
		if done || len(res.Matches) == 0 || page >= res.Paging.Pages {
			break
		}
	}
	return sb.String(), nil
}

// searchMatch is a search hit with its attachments, which slack-go's SearchMessage leaves out.
type searchMatch struct {
	slack.SearchMessage
	Files []slack.File `json:"files"`
}

type searchResult struct {
	Matches []searchMatch `json:"matches"`
	Paging  slack.Paging  `json:"paging"`
	Total   int           `json:"total"`
}

// searchMessages is one page of search.messages, newest first, called directly so the matches keep their files.
func (b *bridge) searchMessages(query string, count, page int) (*searchResult, error) {
	var out struct {
		Messages searchResult `json:"messages"`
	}
	form := url.Values{"query": {query}, "sort": {"timestamp"}, "sort_dir": {"desc"}, "count": {strconv.Itoa(count)}, "page": {strconv.Itoa(page)}, "highlight": {"false"}}
	if err := b.webAPIInto("search.messages", form, &out); err != nil {
		return nil, err
	}
	return &out.Messages, nil
}
