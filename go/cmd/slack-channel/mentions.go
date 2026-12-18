package main

// Outgoing @-mentions: agents write "@Israel Seymour", which Slack shows as plain text and pings nobody. A real
// mention is "<@U…>". Everything the bridge posts for an agent (say, edit, upload comments, the MCP reply tool and
// hub agents' say/upload) goes through resolveOutgoing, which turns a plain @Name into the real mention when it
// names exactly one person, and refuses to post when it looks like a person but names nobody or several people.
// The rules are in the README ("@-mentions in agents' posts").

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// dirUser is one person in the directory: USER_DIRECTORY_URL's JSON (the field names it uses), or Slack's users.list.
type dirUser struct {
	ID       string `json:"slack_id"`
	RealName string `json:"real_name"`
	Handle   string `json:"slack_user"`
	Email    string `json:"email"`
	Display  string `json:"display,omitempty"` // users.list only
}

// directoryRefreshFloor stops a run of unresolved mentions refetching the directory more than once a minute.
const directoryRefreshFloor = time.Minute

var directoryHTTP = &http.Client{Timeout: 15 * time.Second}

// directory is the people an @Name can resolve to. With USER_DIRECTORY_URL it's that JSON array (cached for
// directoryTTL); without, Slack's users.list (cached a day, like `user`). A failed refresh serves the stale copy.
func (b *bridge) directory(refresh bool) ([]dirUser, error) {
	if b.directoryURL == "" {
		if refresh && cacheAge(filepath.Join(b.stateDir, "users.json")) < directoryRefreshFloor {
			refresh = false
		}
		us, err := b.users(refresh)
		if err != nil {
			return nil, err
		}
		out := make([]dirUser, 0, len(us))
		for _, u := range us {
			if !u.Deleted {
				out = append(out, dirUser{ID: u.ID, RealName: u.RealName, Handle: u.Handle, Email: u.Email, Display: u.Display})
			}
		}
		return out, nil
	}
	path := directoryCachePath(b.stateDir, b.directoryURL)
	ttl := b.directoryTTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	if refresh && cacheAge(path) < directoryRefreshFloor {
		refresh = false
	}
	if !refresh {
		if c, ok := loadCache[dirUser](path, ttl); ok {
			return c, nil
		}
	}
	us, err := fetchDirectory(b.directoryURL)
	if err != nil {
		if c, ok := loadCache[dirUser](path, 0); ok {
			logf("user directory: %v; using the cached copy", err)
			return c, nil
		}
		return nil, fmt.Errorf("user directory: %w", err)
	}
	saveCache(path, us) // only the four fields above are kept
	return us, nil
}

func fetchDirectory(url string) ([]dirUser, error) {
	resp, err := directoryHTTP.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	var all []dirUser
	if err := json.NewDecoder(resp.Body).Decode(&all); err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	out := all[:0]
	for _, u := range all {
		if userIDRe.MatchString(u.ID) { // no Slack id, nothing to mention
			out = append(out, dirUser{ID: u.ID, RealName: u.RealName, Handle: u.Handle, Email: u.Email})
		}
	}
	return out, nil
}

// directoryCachePath is per source URL, so a changed USER_DIRECTORY_URL never serves the old directory's ids.
func directoryCachePath(stateDir, url string) string {
	sum := sha256.Sum256([]byte(url))
	return filepath.Join(stateDir, "directory-"+hex.EncodeToString(sum[:6])+".json")
}

func cacheAge(path string) time.Duration {
	st, err := os.Stat(path)
	if err != nil {
		return time.Duration(1<<63 - 1)
	}
	return time.Since(st.ModTime())
}

// reservedMentions are @words that are never people: the agents (their tags are the bridge's own grammar) and
// Slack's broadcasts.
func (b *bridge) reservedMentions() map[string]bool {
	r := map[string]bool{"claude": true, "codex": true, "pi": true, "agents": true, "everyone": true, "here": true, "channel": true}
	for _, a := range b.agentList() {
		r[a.kind] = true
	}
	return r
}

// resolveOutgoing rewrites the plain @-mentions in an agent's post (see rewriteMentions), or says why it can't be
// posted. The directory is only fetched when there's something to look up, and fetched again once if a name misses.
func (b *bridge) resolveOutgoing(text string) (string, error) {
	if b.mentionsOff || !strings.Contains(text, "@") {
		return text, nil
	}
	reserved := b.reservedMentions()
	if !needsDirectory(text, reserved) {
		out, _ := rewriteMentions(text, nil, nil, reserved)
		return out, nil
	}
	dir, err := b.directory(false)
	out, probs := rewriteMentions(text, dir, err, reserved)
	if len(probs) > 0 && err == nil {
		if fresh, ferr := b.directory(true); ferr == nil {
			out, probs = rewriteMentions(text, fresh, nil, reserved)
		}
	}
	if len(probs) > 0 {
		return "", fmt.Errorf("%s", mentionError(probs))
	}
	return out, nil
}

// mentionProblem is an @Token that looks like a person but doesn't name exactly one.
type mentionProblem struct {
	token      string
	candidates []dirUser // several: ambiguous; none: unknown (then hints are near misses)
	hints      []dirUser
	dirErr     error // the directory couldn't be read at all
}

func mentionError(probs []mentionProblem) string {
	var sb strings.Builder
	sb.WriteString("not posted: these @-mentions don't name exactly one person (Slack would show them as plain text and notify nobody):\n")
	for _, p := range probs {
		switch {
		case p.dirErr != nil:
			fmt.Fprintf(&sb, "- @%s: can't check it, %v\n", p.token, p.dirErr)
		case len(p.candidates) > 1:
			fmt.Fprintf(&sb, "- @%s is ambiguous: %s\n", p.token, describeUsers(p.candidates))
		case len(p.hints) > 0:
			fmt.Fprintf(&sb, "- @%s: no one by that name; did you mean %s?\n", p.token, describeUsers(p.hints))
		default:
			fmt.Fprintf(&sb, "- @%s: no one by that name\n", p.token)
		}
	}
	sb.WriteString(`Write the person as <@U…> (or their full name), or \@ for a literal @ (e.g. \@` + probs[0].token + `), then post again.`)
	return sb.String()
}

func describeUsers(us []dirUser) string {
	var s []string
	for i, u := range us {
		if i == 6 {
			s = append(s, fmt.Sprintf("and %d more", len(us)-6))
			break
		}
		name := u.RealName
		if name == "" {
			name = u.Handle
		}
		s = append(s, fmt.Sprintf("%s <@%s>", name, u.ID))
	}
	return strings.Join(s, ", ")
}

// protectedRe is what's never touched: code blocks and spans, Slack's own <…> tokens (<@U…>, <!here>, <#C…>,
// <https://…|…>), and bare URLs.
var protectedRe = regexp.MustCompile("(?s)```.*?```|`[^`\n]*`|<(?:[@#!]|(?i:https?|mailto):)[^<>\n]*>|(?i:\\b(?:https?|ftp)://[^\\s<>]+)")

// mentionTokenRe is a candidate: "@" (or the escaped "\@") and a name-ish word.
// An apostrophe inside a name is part of it ("@O'Connor", "@D’Angelo"); a trailing "'s" is a possessive, trimmed
// off by nameWord.
var mentionTokenRe = regexp.MustCompile(`(\\?)@(\p{L}[\p{L}\p{N}._-]*(?:['\x{2019}]\p{L}[\p{L}\p{N}._-]*)*)`)

// nextWordRe is one more word of a full name: a single space or tab, then letters.
var nextWordRe = regexp.MustCompile(`^[ \t](\p{L}[\p{L}\p{N}-]*(?:['\x{2019}]\p{L}[\p{L}\p{N}-]*)*)`)

// nameWord trims what isn't part of a name off a matched word: trailing ".", "_" or "-" (end of a sentence) and a
// possessive "'s" ("@Aaron's" → "Aaron").
func nameWord(w string) string {
	w = strings.TrimRight(w, "._-")
	lw := strings.ToLower(w)
	if strings.HasSuffix(lw, "'s") || strings.HasSuffix(lw, "\u2019s") {
		w = strings.TrimRight(w[:strings.LastIndexAny(w, "'\u2019")], "._-")
	}
	return w
}

// sameName compares names ignoring case, and curly against straight apostrophes.
func sameName(a, b string) bool {
	return strings.EqualFold(strings.ReplaceAll(a, "\u2019", "'"), strings.ReplaceAll(b, "\u2019", "'"))
}

// agentPossessiveRe follows a name in the agent-addressing grammar: "@dan's claude", "@Israel Seymour’s agents".
// Bridges only answer the real mention ("<@U…>'s claude"), so the name is resolved like any other, and since it
// plainly means a person, a name that doesn't resolve stops the post even in lower case.
var agentPossessiveRe = regexp.MustCompile(`(?i)^\s*['\x{2019}]s\s+@?\x{200b}?(?:claude|codex|pi|agents)\b`)

// needsDirectory says whether text has any @Token outside protected spans that rewriteMentions would look up.
func needsDirectory(text string, reserved map[string]bool) bool {
	need := false
	walkMentions(text, func(m mentionAt) {
		if !m.escaped && !reserved[strings.ToLower(m.word)] {
			need = true
		}
	})
	return need
}

type mentionAt struct {
	start, end int // of "@word" (or "\@word") in text
	word       string
	escaped    bool
}

// walkMentions finds the @Tokens that could be people: not inside protected spans, not glued to a word before
// (emails, paths), not a package scope or path ("@scope/pkg"), not "@word:thing" ("@claude:session").
func walkMentions(text string, fn func(mentionAt)) {
	prot := protectedRe.FindAllStringIndex(text, -1)
	inProt := func(i int) bool {
		for _, p := range prot {
			if i >= p[0] && i < p[1] {
				return true
			}
		}
		return false
	}
	for _, m := range mentionTokenRe.FindAllStringSubmatchIndex(text, -1) {
		start, at := m[0], m[0]
		escaped := m[3] > m[2]
		if escaped {
			at++
		}
		if inProt(at) {
			continue
		}
		if !escaped && !mentionBoundary(text, start) {
			continue
		}
		word := nameWord(text[m[4]:m[5]])
		end := m[4] + len(word)
		if end < len(text) {
			next := text[end]
			if next == '/' || next == '@' || (next == ':' && end+1 < len(text) && !unicode.IsSpace(rune(text[end+1]))) {
				continue
			}
		}
		fn(mentionAt{start: start, end: end, word: word, escaped: escaped})
	}
}

// mentionBoundary says whether an "@" at i starts a mention: at the start, or after a space or opening punctuation /
// markdown (not a letter, digit, ".", "/" or ":": that's an email, a path or a URL).
func mentionBoundary(text string, i int) bool {
	if i == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:i])
	return unicode.IsSpace(r) || strings.ContainsRune("([{\"'*_~,;\u201c\u2018", r)
}

// looksLikePerson is an unresolved @Token that should stop the post rather than go out as text: a capitalised word
// with lower case after it ("@Dan", "@Israel"). "@here"-style words, "@TODO", "@v2" and "@types" don't.
func looksLikePerson(word string) bool {
	r, n := utf8.DecodeRuneInString(word)
	if !unicode.IsUpper(r) {
		return false
	}
	lower := false
	for _, c := range word[n:] {
		if unicode.IsDigit(c) {
			return false
		}
		if unicode.IsLower(c) {
			lower = true
		}
	}
	return lower
}

// rewriteMentions turns each plain @Name that names exactly one person in dir into "<@ID>" and drops the backslash
// from "\@". It returns the problems (ambiguous or unknown person-like names); the text is only meant to be posted
// when there are none. dirErr is why dir is missing, if it is.
func rewriteMentions(text string, dir []dirUser, dirErr error, reserved map[string]bool) (string, []mentionProblem) {
	var sb strings.Builder
	var probs []mentionProblem
	seen := map[string]bool{}
	last := 0
	walkMentions(text, func(m mentionAt) {
		if m.start < last { // swallowed by the previous full name
			return
		}
		if m.escaped {
			sb.WriteString(text[last:m.start])
			sb.WriteString(text[m.start+1 : m.end]) // "@word" without the backslash
			last = m.end
			return
		}
		if reserved[strings.ToLower(m.word)] { // "@claude", "@everyone's claude"
			return
		}
		person := looksLikePerson(m.word) || agentPossessiveRe.MatchString(text[m.end:])
		// the longest full name first: "@Israel Seymour", "@Mary Ann Smith"
		words, ends := []string{m.word}, []int{m.end}
		for len(words) < 3 {
			w := nextWordRe.FindStringSubmatchIndex(text[ends[len(ends)-1]:])
			if w == nil {
				break
			}
			base := ends[len(ends)-1]
			word := nameWord(text[base+w[2] : base+w[3]])
			words = append(words, word)
			ends = append(ends, base+w[2]+len(word))
			if base+w[2]+len(word) < base+w[3] {
				break // "Seymour's": the name ends here
			}
		}
		for n := len(words); n >= 2; n-- {
			if ids := matchFullName(dir, strings.Join(words[:n], " ")); len(ids) > 0 {
				token := text[m.start+1 : ends[n-1]]
				if len(ids) == 1 {
					sb.WriteString(text[last:m.start])
					sb.WriteString("<@" + ids[0].ID + ">")
					last = ends[n-1]
				} else if !seen[token] {
					seen[token] = true
					probs = append(probs, mentionProblem{token: token, candidates: ids})
				}
				return
			}
		}
		if dir == nil && dirErr != nil {
			if person && !seen[m.word] {
				seen[m.word] = true
				probs = append(probs, mentionProblem{token: m.word, dirErr: dirErr})
			}
			return
		}
		ids := matchOneWord(dir, m.word)
		switch {
		case len(ids) == 1:
			sb.WriteString(text[last:m.start])
			sb.WriteString("<@" + ids[0].ID + ">")
			last = m.end
		case len(ids) > 1:
			if !seen[m.word] {
				seen[m.word] = true
				probs = append(probs, mentionProblem{token: m.word, candidates: ids})
			}
		case person:
			if !seen[m.word] {
				seen[m.word] = true
				probs = append(probs, mentionProblem{token: m.word, hints: nearMisses(dir, m.word)})
			}
		}
	})
	sb.WriteString(text[last:])
	return sb.String(), probs
}

// matchFullName is everyone whose real or display name is exactly phrase (case aside).
func matchFullName(dir []dirUser, phrase string) []dirUser {
	return distinctUsers(dir, func(u dirUser) bool {
		return sameName(u.RealName, phrase) || sameName(u.Display, phrase)
	})
}

// matchOneWord is everyone a single word names exactly: handle, display name, a one-word real name, the email's
// local part, or the first name. Every way counts, so a handle that is also someone else's first name is ambiguous.
func matchOneWord(dir []dirUser, word string) []dirUser {
	return distinctUsers(dir, func(u dirUser) bool {
		local, _, _ := strings.Cut(u.Email, "@")
		first, _, _ := strings.Cut(strings.TrimSpace(u.RealName), " ")
		for _, f := range []string{u.Handle, u.Display, u.RealName, local, first} {
			if f != "" && sameName(f, word) {
				return true
			}
		}
		return false
	})
}

// nearMisses are hints for an unknown name: someone whose name or handle starts with it ("@Dan" → Daniel).
func nearMisses(dir []dirUser, word string) []dirUser {
	w := strings.ToLower(word)
	return distinctUsers(dir, func(u dirUser) bool {
		for _, f := range append(strings.Fields(strings.ToLower(u.RealName)), strings.ToLower(u.Handle), strings.ToLower(u.Display)) {
			if f != "" && strings.HasPrefix(f, w) {
				return true
			}
		}
		return false
	})
}

func distinctUsers(dir []dirUser, keep func(dirUser) bool) []dirUser {
	var out []dirUser
	seen := map[string]bool{}
	for _, u := range dir {
		if u.ID != "" && !seen[u.ID] && keep(u) {
			seen[u.ID] = true
			out = append(out, u)
		}
	}
	return out
}
