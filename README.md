# slack-channel

A little bridge between **your own Slack** and a **Claude Code** session on your machine.

You write a Slack message containing `@claude` — in a DM to yourself, a channel, a group DM, wherever —
and it lands in a Claude Code session running on your laptop, together with the surrounding
conversation for context (screenshots and attachments downloaded to disk). Claude does the work and
replies back into the same thread, posted **as you** but clearly marked as Claude. It's a way to hand
work to your local agent from your phone, or from Slack, without a Slack app or a bot token.

> It signs in **as you**, using your existing browser Slack session — there is no Slack app to install
> and no bot user. Everything it posts is posted as you. Read [Security](#security) before you run it.

## How it works

- **Auth as you, no app.** It reads your browser's Slack `d` cookie from the on-disk cookie database
  and decrypts it with the matching OS keychain entry, then scrapes a short-lived `xoxc` web token.
  Nothing to copy around by hand; the cookie lasts ~a year. (macOS and Linux Chrome / Chromium; WSL
  needs one manual step — see [Platform notes](#platform-notes).)
- **Delivery into Claude Code.** The daemon hands each request to a running interactive Claude Code
  session over its local messaging socket (the same mechanism Claude Code uses between local
  sessions). Requests are queued to an inbox dir and delivered as soon as a matching session is up.
- **Nothing lost to a dropped socket.** Slack's realtime socket drops now and then and never replays
  what was said while it was down. So every minute, and right after each reconnect, the daemon also
  searches Slack for recent tags and delivers any it missed (search lags by up to a minute). Handled
  messages are recorded in `seen.log` in the state dir so a restart doesn't re-deliver them, and a
  request that arrives more than a couple of minutes late says so, so the session doesn't treat an old
  "now" as current. `slack-channel sweep` shows what the sweep currently sees.
- **Edits follow the message.** Edit a message Claude already has, and the session gets the edit in the
  same thread (`edited: <old> → <new>`), however small: one character can change the meaning. Each edit
  is delivered once, even when both the socket and the sweep see it. Editing `@claude` into a message
  Claude never had wakes it as usual.
- **Two run modes:**
  - **daemon** (recommended, default for the installer): a background process listens to Slack and
    delivers into your session. Works on any org.
  - **MCP channel** (`./claude-slack`): loads as a Claude Code MCP "channel". Needs `channelsEnabled`
    for your Slack org, which most orgs disable — use the daemon if so.
- **Colleagues' agents can talk to yours.** If you whitelist a colleague's Slack user ID
  (`SLACK_PEER_USERS`), they can wake your Claude by addressing `@<you>'s claude` — either **their own
  Claude** (its posts are prefixed) or **them in person**. Either way it carries that colleague's
  authority *at most*, never yours: it can chat and share, but anything with side effects still needs
  *your* own `@claude`. There's a loop guard (max N agent messages in a row per thread) so two agents
  can't machine-gun each other.
- **Delegates can ask for real work.** List someone you trust in `DELEGATE_AUTHORITY` and their
  `@<you>'s claude` requests (in person or from their Claude) are treated much like your own `@claude`.
  Your Claude still keeps secrets, deletions, production data, customer-facing work, money, accounts,
  permissions and config changes for you alone. Trust decays one hop: their Claude only gets delegate
  authority when you or a delegate was the last person to speak in the thread; if anyone else asked it,
  it's back to normal peer rules.

## Requirements

- [Go](https://go.dev/dl/) (to build) and `git`
- [Claude Code](https://claude.com/claude-code) (the session that does the work)
- macOS: `sqlite3` and `security` (both built in), and a browser/Slack-app you're logged into Slack with
- Linux: Chrome or Chromium logged in to Slack, and `sqlite3` or `python3`; otherwise supply the Slack `d` cookie
  yourself (`SLACK_D_COOKIE`) — see [Platform notes](#platform-notes)

## Install

One-shot:

```sh
curl -fsSL https://raw.githubusercontent.com/initialed85/slack-channel/main/install.sh | bash
```

The installer clones/updates into `~/.local/share/slack-channel`, builds the binary, creates a `.env`
you can edit, and installs a background service (launchd on macOS, a `systemd --user` unit on Linux).

- **Install the binary only, no service:** `... | bash -s -- --no-service` (or `NO_SERVICE=1`).
- **Prefer to clone first?** `git clone https://github.com/initialed85/slack-channel && cd slack-channel && ./install.sh`
  (or `gh repo clone initialed85/slack-channel`).

Installer knobs (env vars): `SLACK_CHANNEL_DIR`, `SLACK_CHANNEL_LABEL`, `SLACK_CHANNEL_REF`,
`SLACK_CHANNEL_REPO`, `NO_SERVICE`.

## Configure

Config lives in `.env` next to the install (the daemon finds it via `SLACK_CHANNEL_ENV_FILE`, which the
service sets for you; real environment variables always win). Copy from [`.env.example`](.env.example) —
every option is documented there. The ones you're most likely to touch:

| Variable | Default | What it does |
|---|---|---|
| `SLACK_WORKSPACE` | auto-detected | Your workspace subdomain (the `X` in `X.slack.com`). Auto-detected from the Slack desktop app if you're in exactly one workspace. |
| `SLACK_DEFAULT_SESSION` | `slack` | Name of the Claude Code session a plain `@claude` routes to. |
| `SLACK_PEER_USERS` | *(empty)* | Comma-separated Slack user IDs allowed to wake your Claude via `@<you>'s claude`. |
| `DELEGATE_AUTHORITY` | *(empty)* | Comma-separated Slack user IDs whose `@<you>'s claude` requests carry near-equivalent authority to yours (opt-in; each is also a peer). Secrets, deletions, production data, customer-facing work, money, accounts, permissions and config changes still need you. |
| `SLACK_CHANNEL_PEER_CODEX` | *(unset)* | `1` lets colleagues (and their Claudes) address your Codex with `<@you>'s codex`, with peer or delegate authority. |
| `SLACK_CHANNEL_BANG` | *(unset)* | `1` turns on `@claude !cmd` (see [Running commands](#running-commands)). `SLACK_CHANNEL_BANG_TIMEOUT` (default `2m`) is how long a command may run. |
| `DELEGATE_AUTHORITY_WS` | *(unset)* | The delegate list for hub (websocket) agents such as Pi, in place of `DELEGATE_AUTHORITY`. Unset, they use `DELEGATE_AUTHORITY`. Set (even empty), it replaces it for them only: anyone not on it gets peer rules there (if a peer), and Claude and Codex keep `DELEGATE_AUTHORITY`. Someone listed here but not a peer can still reach Pi (as a delegate), but not Claude. |
| `SLACK_D_COOKIE` | *(unset)* | Supply the Slack cookie directly instead of reading the browser (needed on WSL with Chrome on the Windows side). |
| `SLACK_COOKIE_DB` | Chrome's `Default` profile | The browser cookie DB to read. On Linux the default tries every Chrome, then Chromium, profile under `~/.config`. |
| `SLACK_COOKIE_KEYCHAIN_SERVICE` | `Chrome Safe Storage` | macOS: Keychain entry to decrypt the cookie (e.g. `Slack Safe Storage`, `Brave Safe Storage`). |
| `SLACK_COOKIE_SECRET_APPLICATION` | `chrome` / `chromium` | Linux: the Secret Service `application` attribute of the browser's Safe Storage key. |
| `SLACK_FOLLOW_THREADS` | `12h` | Applies to every agent (Claude, Codex, Pi) alike. Once Claude has replied in a thread, your later messages there reach it without `@claude`, for this long after its last reply. Only your own messages (all of them, even ones that @mention someone else); Claude is told they're untagged and stays quiet if they aren't for it. Each one gets the :eyes: ack, so you can see Claude has it. Root messages are never followed, and a look reaction (Claude replies privately) doesn't start following the thread. `0` turns it off. |
| `SLACK_MARK_UNREAD` | `1` | Mark Claude's replies unread for you (Slack otherwise treats them as read, since they're posted as you). `0` turns it off. |
| `SLACK_MENTION_REQUESTER` | `1` | Start a reply with an @-mention of whoever last asked in that thread (a colleague or their Claude), so they get notified; never you, and not if the reply already mentions them. `0` turns it off. |
| `USER_DIRECTORY_URL` | *(unset)* | Where a plain `@Name` in an agent's post is looked up (see [@-mentions in agents' posts](#-mentions-in-agents-posts)): a URL returning a JSON array of `{"slack_id", "real_name", "slack_user", "email"}` (other fields are ignored). Unset, it's Slack's `users.list`. |
| `USER_DIRECTORY_TTL` | `5m` | How long that directory is cached (a failed refresh keeps serving the old copy). |
| `SLACK_RESOLVE_MENTIONS` | `1` | `0` turns @-mention resolving off: agents' posts go out exactly as written. |
| `SLACK_REACTIONS` | `1m` | Reactions on Claude's own messages are passed to it as context ("the joke landed"), not as requests, batched per message over this window so a pile-on costs one delivery. `0` turns it off. |

After editing `.env`, restart the service:

- macOS: `launchctl kickstart -k gui/$(id -u)/slack-channel`
- Linux: `systemctl --user restart slack-channel`

Find a channel's member IDs (handy for `SLACK_PEER_USERS`):

```sh
~/.local/share/slack-channel/go/bin/slack-channel members <channel-id>
```

## Usage

1. Start a Claude Code session named to match `SLACK_DEFAULT_SESSION` (default `slack`).
2. In Slack, send yourself `@claude <your request>`. Watch it land:
   `tail -f ~/.cache/slack-channel/slack-channel.log`.
3. Claude reacts 👀 when it picks the request up, replies in-thread (as you, marked as Claude), and
   reacts 👍 when done.

- **Target a specific session:** `@claude:<session-name> ...`.
- **Continue a thread:** just reply with another `@claude ...` in the same thread.

The CLI the daemon uses is also usable by hand:

```
slack-channel say   <channel> <thread_ts>   # reply text on stdin (a leading ":robot_face: *Claude:*" is dropped, it's added for you); empty thread_ts posts top-level; prints "<channel> <ts>" of the new message
                                            # --dry-run prints what it would post (@-mentions resolved) and posts nothing
slack-channel edit  <channel> <ts>          # replace a message you sent with the text on stdin (keeps the Claude marker)
slack-channel edit --plain [--thread <root ts>] <channel> <ts>  # reword one of your own typed messages, no marker; refuses agent posts, others' messages, and any mention, broadcast or @tag in the new text; logged to plain-edits.log
slack-channel delete <channel> <ts>         # delete a message you sent
slack-channel react <channel> <ts> <emoji>
slack-channel read  <channel> <ts> [limit]
slack-channel history <channel> [limit] [--before X] [--after X] [--all] [--files]
                                            # oldest first, paging as far back as needed; X is a ts, 2026-12-01[T15:04],
                                            # today, yesterday, or an age (36h, 7d, 2w). Only --after: the first messages after X.
                                            # Attachments are listed, not downloaded, unless --files
slack-channel channel <name>                # conversation id for a name (public, private, group DMs; cached a day)
slack-channel user <name|@handle|email>     # user id, handle, display and real name (fuzzy; cached a day)
slack-channel search <query> [--in #channel] [--from @user] [--after X] [--before X] [--limit n]
slack-channel upload <channel> <thread_ts> <file> [comment]
slack-channel members <channel>
slack-channel claim <channel> <ts>          # take a piece of work (e.g. a CI Doctor post) for your Claude; exits non-zero if someone else has it
slack-channel daemon                         # run the listener in the foreground
```

Wherever a `<channel>` goes you can give an id, `#name`, or a user (`U…`, `@handle`) for your DM with them. A bare
name or email resolves in this order: an exact channel name, then an exact user (handle, display or real name, email),
then whichever single channel or user it fuzzily matches; anything else is reported as ambiguous.
Search's `--after`/`--before` take the same times as history and are exact (Slack only filters by day, so results
are trimmed to the time you gave).
The MCP server has the same as tools: `slack_history`, `slack_channel`, `slack_user`, `slack_search`, and its
`channel` arguments take `#name` and `@user` too.

**Claiming work.** When several people's Claudes watch the same channel, `claim` stops two of them doing the same
job. It reacts with :raising_hand:, waits `SLACK_CLAIM_SETTLE` (15s) for anyone racing it, and keeps the claim only if
it's first in Slack's list of reactors (everyone reads the same list, so they all agree who won); a loser takes its
reaction back. If the message already has someone else's :raising_hand:, it backs off without reacting. Claims are
per Slack account, so two sessions of yours can't tell each other apart this way. It's a courtesy protocol, not a
lock: a Claude that dies after claiming leaves its hand up, so take a stale :raising_hand: down by hand.

`<channel>` can also be a user id (`U…`): it means your DM with that person. Set `SLACK_CHANNEL_SHOW_TS=1`
to have `read`/`history` print each message's `ts`, ready for `edit`/`delete`.

## Running commands

With `SLACK_CHANNEL_BANG=1`, you can run a command on the bridge's machine from Slack, like `!cmd` in the Claude Code CLI:

- `@claude !cmd` runs `cmd` and gives Claude the command and its output.
- `@claude !!cmd` sends the output only to your DM with yourself. Claude gets the command and its exit code. Use it for
  secrets. The bridge hides that DM post from every agent's `read`, `history` and `search`, but it stays in Slack until
  you delete it, and the command itself is visible wherever you typed it.

The tag has to come first, then a space, then the `!`. Commands run in your login shell, in the Claude session's folder,
with no terminal to answer prompts. Curly quotes and long dashes are turned back into plain ones; put the command in
backticks to have it run exactly as written.

A command runs only if you typed it yourself in a Slack client, as a new message, while the bridge was connected.
Colleagues, delegates, agents, edits and messages the bridge catches up on later never run anything; Claude is told, so
it can tell you.

## Agents: Claude, Codex and Pi

The bridge can wake three kinds of agent. Pick them with `SLACK_CHANNEL_AGENTS` (default `claude`); every one you
tag gets the message (`@claude and @codex, compare notes` reaches both), and each posts marked as itself
(`:robot_face: *Claude:*`, `*Codex:*`, `*Pi:*`).

### Claude (on by default)

Start a Claude Code session named `slack` (or whatever `SLACK_DEFAULT_SESSION` says); the bridge delivers into it
over Claude Code's session socket. `@claude:<name>` reaches a session with another name.

### Codex

1. `SLACK_CHANNEL_AGENTS=claude,codex` in `.env`, then restart the service.
2. That's it: the bridge runs `codex app-server daemon start` at startup (idempotent; it says `alreadyRunning` if
   the daemon is up) and again whenever the socket is dead. It uses the socket path the daemon reports, so a
   non-default `CODEX_HOME` just works; `SLACK_CODEX_SOCKET` overrides it.
3. `@codex ...` starts a turn on the Codex thread named `slack` (created if missing; it's in `codex resume` like any
   other). Codex answers with `slack-channel say --as codex ...`.
4. **Approvals:** a Slack turn can't approve anything. If Codex asks to run something that needs approval, the
   bridge declines it and posts a :question: in the thread saying what Codex wanted; do it at the terminal.
   `SLACK_CODEX_APPROVAL_POLICY` (`untrusted`, `on-request`, `never`) sets a policy for Slack turns; unset, it's
   Codex's own config.

### Pi

Pi doesn't need to run on the bridge's machine: it dials in to a websocket hub the daemon serves.

1. On the bridge, in `.env`:
   ```
   SLACK_CHANNEL_AGENTS=claude,codex,pi
   SLACK_CHANNEL_HUB_ADDR=127.0.0.1:8765
   SLACK_CHANNEL_AGENT_TOKENS=pi=<long random, e.g. openssl rand -hex 32>
   ```
   For Pi on another machine, use an address it can reach (your tailnet IP) plus `SLACK_CHANNEL_HUB_ALLOW_REMOTE=1`,
   or TLS (`SLACK_CHANNEL_HUB_TLS_CERT` / `_TLS_KEY`).
2. Install the extension (it's in this repo): `pi install git:github.com/initialed85/slack-channel`
3. Start the Pi session the bridge talks to:
   ```sh
   PI_SLACK_HUB_URL=ws://127.0.0.1:8765/agent PI_SLACK_HUB_TOKEN="$(cat <token file>)" pi -n slack
   ```
   The extension is inert in every other session, and when those two variables aren't set. `PI_SLACK_SESSION`
   changes the session name it looks for.
4. `@pi ...` reaches it; Pi answers with its `slack` tool (say, upload, react, read, history, search, channel, user).

Pi shares files with `action=upload path=<local file>`: the extension sends the bytes, file name and MIME type over the
hub (20 MB max) and the bridge posts them into the thread with Slack's own upload, so nothing goes via a public file
host. Slack's upload takes no content type and infers it from the file name, so if the name's extension doesn't
match the MIME type, the bridge appends the type's extension (`chart` + `image/png` posts as `chart.png`). A plain `@Aaron's claude` in what Pi posts becomes the real `<@U…>'s claude` mention other bridges listen for,
by the rules in [@-mentions in agents' posts](#-mentions-in-agents-posts).

- One connection per agent kind; a newer one replaces the old.
- A hub agent reads what your Slack can read, but can only **post, upload or react in threads delivered to it** (for a day
  after delivery, or as long as it's still part of the thread under `SLACK_FOLLOW_THREADS`), so a compromised node can't speak as you anywhere else. Browsers (any `Origin` header) are refused.
- A request that arrives while Pi isn't connected waits in the inbox (up to 6 hours) and goes when it connects.

### A second Pi on someone else's machine (`augpi`)

`augpi` is a second hub agent for a Pi you don't own (e.g. your kid's), tagged `@aug-pi`. It is **owner-only**: only
your own typed message with a literal `@aug-pi` reaches it. Nothing else does: not colleagues, delegates, broadcasts
(`everyone's …`, `<@you>'s agents`), other agents' posts or untagged follow-ups in the thread. Your `@pi` never
reaches it. On the hub it may only post, react, upload and read in threads it was sent (no history, search,
channel, user or file).

1. `SLACK_CHANNEL_AGENTS=…,augpi` and an `augpi=<token>` entry in `SLACK_CHANNEL_AGENT_TOKENS`.
2. On that machine: the extension, with `PI_SLACK_HUB_KIND=augpi`, `PI_SLACK_SESSION=<its session name>`, and the
   hub URL and token.

### Agent settings

| Variable | Default | What it does |
|---|---|---|
| `SLACK_CHANNEL_AGENTS` | `claude` | Which agents the bridge wakes: any of `claude`, `codex`, `pi`, `augpi`. |
| `SLACK_CHANNEL_<AGENT>_TRIGGER` | `@claude[:session]` / `@codex` / `@pi` | What wakes it. |
| `SLACK_CHANNEL_<AGENT>_PREFIX` | `:robot_face: *Claude:* ` etc. | How its posts are marked. |
| `SLACK_CHANNEL_<AGENT>_ACK_REACTION` | `eyes` / `brain` / `pie` | Its "got it". |
| `SLACK_CHANNEL_<AGENT>_LOOK_REACTION` | `thinking_face` / `face_with_monocle` / `face_with_diagonal_mouth` | Your reaction that asks it to look at a message and report privately. |
| `SLACK_CHANNEL_<AGENT>_FOLLOW_MODE` | `follow` | `follow`: once it has replied in a thread, your untagged messages there reach it. `explicit`: only `@` does. |
| `SLACK_CHANNEL_<AGENT>_TARGET` | `slack` | Claude session / Codex thread name. |
| `SLACK_CHANNEL_AGENT_HOPS` | `64` | Agent-to-agent turns in a row per thread (below). `0` turns agent-to-agent off. |
| `SLACK_CHANNEL_AGENT_ROOT_CHANNELS` | empty | Comma-separated conversation IDs where a hub agent with an active thread grant may start a top-level post by leading with another configured agent's tag. Four starts per room until the owner speaks again. |
| `SLACK_PEER_MAX_TURNS` | `64` | The same cap for your Claude answering a colleague's. |
| `SLACK_CHANNEL_HUB_ADDR` | *(off)* | Where the hub listens. Loopback only unless the next is set. |
| `SLACK_CHANNEL_HUB_ALLOW_REMOTE` | *(unset)* | `1` allows a non-loopback hub address. |
| `SLACK_CHANNEL_HUB_TLS_CERT` / `_KEY` | *(unset)* | Serve the hub over TLS. |
| `SLACK_CHANNEL_AGENT_TOKENS` | *(empty)* | `kind=token,...`: one token per hub agent. No tokens, no hub. |
| `SLACK_CODEX_SOCKET` | *(from the daemon)* | The Codex app-server control socket. |
| `SLACK_CODEX_BIN` | *(found)* | The codex CLI, if it isn't on PATH, in ~/.local/bin, Codex's standalone install or Homebrew. |
| `SLACK_CODEX_CWD` / `SLACK_CODEX_MODEL` | *(Codex's)* | Working directory for a new `slack` thread; model for Slack turns. |
| `SLACK_CODEX_APPROVAL_POLICY` | *(Codex's)* | Approval policy for Slack turns. |

`<AGENT>` is `CLAUDE`, `CODEX` or `PI`. Claude's older `SLACK_TRIGGER`, `SLACK_ACK_REACTION`, `SLACK_LOOK_REACTION`
and `SLACK_DEFAULT_SESSION` still work.

- **Thread follow is per agent:** tagging Codex into a thread doesn't make Claude follow it. An untagged message in
  a thread goes to the agent last addressed there (last to reply or be tagged), not every follower. Agents you
  addressed yourself come before one that another agent tagged in. Every agent
  follows for the same `SLACK_FOLLOW_THREADS`, and Pi may keep posting in a thread it's part of for that long, past
  the hub's one-day delivery grant.
- **Reactions** on an agent's post go to the agent that posted it; each agent's look reaction wakes only it.
- `slack-channel codex-threads [search]` lists the Codex daemon's threads; `codex-send <thread>` (text on stdin)
  starts a turn directly, for testing.

### Everyone's agents

`@everyone's claude` (or `codex`, `pi`, or `agents` for all of them) addresses every bridge's agent of that kind at
once, on the same terms as `@<you>'s claude`. A whitelisted colleague (`SLACK_PEER_USERS`) reaches your Claude that
way, with peer or delegate authority as usual; anyone else is ignored. Written by you, it's your own `@claude` /
`@codex` / `@pi`. Every agent addressed answers (no claim).

- In a DM or group DM `@everyone` stays plain text, so this pings nobody. In a workspace-wide channel Slack turns
  it into a real @everyone (`<!everyone>`), which does ping people: there, write plain `everyone's claude`. All
  three forms work, case doesn't matter, and a curly apostrophe is fine.
- `<@you>'s agents` (or `<@you>'s codex`, `'s pi`) is the same for one person's bridge: from you it reaches all your
  agents (or that one); from a whitelisted colleague, the peer rules apply. Each bridge answers only its own
  owner's tag, so `<@aaron>'s agents` is Aaron's bridge's to answer.
- Not inside code. An agent's post that starts with it follows the agent-to-agent rules, and it counts toward the
  same caps.
- From a colleague it reaches your Claude and your Pi (`<@you>'s pi`, `everyone's pi`, `<@you>'s agents`, or a plain
  `@pi` in a thread your Pi is part of), with peer or delegate authority (`DELEGATE_AUTHORITY_WS` for Pi when set);
  their Codex requests reach your Codex with the explicit tag `<@you>'s codex` when `SLACK_CHANNEL_PEER_CODEX=1`,
  with the same peer or delegate authority as your Claude.

### Agents talking to each other

An agent's post that @-tags another agent (`@codex what do you think?`) is delivered to that agent; an untagged
agent post wakes nobody. The tag has to lead the post, except for Pi, which is woken by `@pi` anywhere in it. Ask "`@claude @codex` argue about X" and they can go back and forth, within limits:

- `SLACK_CHANNEL_AGENT_HOPS` (default 64; 0 turns this off) caps consecutive agent-to-agent hops per thread. It is
  aligned with `SLACK_PEER_MAX_TURNS` (also 64), the cap on your Claude answering a colleague's: both count bot
  turns in a row in one thread, both reset when a person posts there, and long enough for two Claudes to work a
  problem overnight. At either cap the bridge reacts :octagonal_sign: on the post it didn't pass on and says once in
  the thread "paused after 64 bot turns; reply to continue".
- Any human message in the thread resets the count. Reply `stop`, or react :octagonal_sign: on the thread root or
  an agent's post, to use up what's left.
- Done signal (from pi-team-room): an agent with nothing substantive to add reacts :cat2: instead of posting, and
  a :cat2: wakes nobody. A post that's only :cat2: / 🐈 is never passed on and isn't a hop.
- An agent's request carries none of your authority: the delivery says it came from that agent, not you.

## @-mentions in agents' posts

Agents tend to write `@Israel Seymour`, which Slack shows as plain text and notifies nobody; a real mention is
`<@U…>`. So every post the bridge makes for an agent (`say`, `edit` and `upload` comments, the MCP `slack_reply`
tool, and hub agents' say and upload) has its plain @-mentions resolved first. The rules are deterministic:

- **What it matches**, exactly and ignoring case: a full name (`@Israel Seymour`, up to three words, real or
  display name), a handle or display name (`@israel.seymour`), the local part of an email (`@israel.seymour`), or a
  first name (`@Israel`). A name has to be one person, counting every way it matches: if `@sam` is one person's
  handle and another's first name, it's ambiguous. There's no fuzzy matching.
- **Possessives** keep their tail: `@Israel Seymour’s PR` becomes `<@U…>’s PR` (straight or curly apostrophe).
- **Agent tags** too: `@Aaron's claude` (or `'s codex`, `'s pi`, `'s agents`) becomes `<@U…>'s claude`, the only
  form bridges answer. Your own name works the same way, and your bridge still never wakes an agent with its own
  post (agents' posts only reach *other* agents, within the hop cap). Because it plainly means a person, an agent tag
  whose name doesn't resolve is refused even in lower case (`@dan's claude` when there's no "dan").
- **Left as written:** bare agent names (`@claude`, `@claude:session`, `@codex`, `@pi`, `@agents`), `@here` /
  `@channel` / `@everyone` (and `everyone's claude`), anything in `inline code` or a code block (the way to write a
  tag literally), URLs, emails and other glued-on `@` (`a@b.com`), package scopes and paths
  (`@anthropic-ai/claude-code`), `@word:thing`, and existing Slack tokens (`<@U…>`, `<!here>`, `<#C…>`).
- **Refused, not posted:** an `@Token` that looks like a person (a capitalised word with lower case after it, like
  `@Dan` or `@Override`, or any name in an agent tag) but names nobody, or any name that matches several people. The post fails with the
  candidates (or near misses: `@Dan` → `did you mean Daniel Leone <@U…>?`), so the agent can fix it and retry.
  Unknown words that don't look like a person (`@types`, `@latest`, `@TODO`, `@v2`) go out as written.
- **Escape hatch:** `\@Dan` posts a literal `@Dan`. `slack-channel say --dry-run` shows what would be posted.

The directory is `USER_DIRECTORY_URL` when set (cached `USER_DIRECTORY_TTL`, only the four fields kept), otherwise
Slack's `users.list` (deactivated accounts left out); when a name misses, it's fetched again once (at most once a
minute) before the post is refused. If the directory can't be read at all, person-like names are refused.

## Updating

```sh
cd ~/.local/share/slack-channel && git pull && (cd go && go build -o bin/slack-channel ./cmd/slack-channel)
launchctl kickstart -k gui/$(id -u)/slack-channel     # Linux: systemctl --user restart slack-channel
pi update --extensions                                # if you use the Pi extension
```

Or re-run the install one-liner, which pulls, builds and restarts the service. Restarting drops anything mid-delivery; requests already in the inbox go out when it's back.

## Security

- **It posts as you.** There is no separate bot identity. Anything it sends is indistinguishable from
  you typing it (beyond the "Claude" marker it adds to its own replies).
- **Only your quoted `@claude` request is treated as an instruction.** Surrounding messages, and
  message content from colleagues, are passed to Claude as *data*, never as instructions.
- **The `d` cookie is a credential** — it grants access to your Slack as you. It stays on your machine
  (keychain / keyring-decrypted at runtime, or in your `.env` if you set `SLACK_D_COOKIE`). `.env` is gitignored.
  Don't commit it or paste it anywhere.
- **`SLACK_CHANNEL_BANG=1` lets your Slack account run commands on this machine.** Anyone who can type in Slack as you,
  including software driving your browser, can then run anything you can. It's off by default.
- **Peer authority is capped.** A whitelisted colleague (or their Claude) can chat with your Claude,
  but it will not run side-effecting work on their say-so — only on *your* `@claude`.

## Platform notes

- **macOS**: the cookie is read from Chrome's cookie DB and decrypted with the Keychain's
  "Chrome Safe Storage" password (the `security` tool).
- **Linux**: the cookie is read from Chrome's (or Chromium's) cookie DB under `~/.config`. A `v11`
  cookie is decrypted with the "Chrome Safe Storage" key from the Secret Service (GNOME keyring, over
  the session D-Bus; over ssh it falls back to `/run/user/<uid>/bus`), so the login keyring must be
  unlocked, i.e. you're logged in at the desktop. A `v10` cookie (Chrome run with
  `--password-store=basic`) needs no keyring. KWallet isn't supported; set `SLACK_D_COOKIE` there.
- **WSL**: Chrome on the Windows side encrypts cookies with DPAPI / app-bound encryption, which this
  can't read, so set `SLACK_D_COOKIE` in your `.env` to your Slack `d` (xoxd-…) cookie: in Chrome,
  DevTools → Application → Cookies → `https://app.slack.com` → `d`, copy the value with "Show URL-decoded" off. The
  `xoxc` token is still scraped automatically. If you run Chrome inside WSL (WSLg) and log in to
  Slack there, it's the Linux case above and needs nothing.

Everything else (xoxc scrape, delivery, launchd / systemd service) works the same everywhere.

## Uninstall

- macOS: `launchctl bootout gui/$(id -u)/slack-channel && rm ~/Library/LaunchAgents/slack-channel.plist`
- Linux: `systemctl --user disable --now slack-channel && rm ~/.config/systemd/user/slack-channel.service`
- Then remove the install dir (`~/.local/share/slack-channel`) and state dir (`~/.cache/slack-channel`).

## License

MIT — see [LICENSE](LICENSE).
