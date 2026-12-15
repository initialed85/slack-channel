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
  Nothing to copy around by hand; the cookie lasts ~a year. (macOS is the smooth path — see
  [Platform notes](#platform-notes).)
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
- Linux: you must supply the Slack `d` cookie yourself (`SLACK_D_COOKIE`) — see [Platform notes](#platform-notes)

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
| `SLACK_D_COOKIE` | *(unset)* | Supply the Slack cookie directly instead of reading the browser (required on Linux). |
| `SLACK_COOKIE_KEYCHAIN_SERVICE` | `Chrome Safe Storage` | Keychain entry to decrypt the cookie (e.g. `Slack Safe Storage`, `Brave Safe Storage`). |
| `SLACK_FOLLOW_THREADS` | `12h` | Once Claude has replied in a thread, your later messages there reach it without `@claude`, for this long after its last reply. Only your own messages (all of them, even ones that @mention someone else); Claude is told they're untagged and stays quiet if they aren't for it. Each one gets the :eyes: ack, so you can see Claude has it. Root messages are never followed, and a look reaction (Claude replies privately) doesn't start following the thread. `0` turns it off. |
| `SLACK_MARK_UNREAD` | `1` | Mark Claude's replies unread for you (Slack otherwise treats them as read, since they're posted as you). `0` turns it off. |
| `SLACK_MENTION_REQUESTER` | `1` | Start a reply with an @-mention of whoever last asked in that thread (a colleague or their Claude), so they get notified; never you, and not if the reply already mentions them. `0` turns it off. |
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
slack-channel edit  <channel> <ts>          # replace a message you sent with the text on stdin (keeps the Claude marker)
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

## Codex (and other agents)

Besides Claude, the bridge can wake Codex: `@codex ...` in Slack starts a turn on the Codex thread named `slack`
(created if missing) in the Codex app-server daemon (`codex app-server daemon start`; the bridge starts it if it
isn't up). Codex answers with `slack-channel say --as codex ...`, so its posts are marked `:robot_face: *Codex:*`.
Turn it on with `SLACK_CHANNEL_AGENTS=claude,codex`. Each agent has its own settings:

| Variable (`<AGENT>` = `CLAUDE`, `CODEX`) | Claude default | Codex default |
|---|---|---|
| `SLACK_CHANNEL_<AGENT>_TRIGGER` | `@claude[:session]` | `@codex` |
| `SLACK_CHANNEL_<AGENT>_PREFIX` | `:robot_face: *Claude:* ` | `:robot_face: *Codex:* ` |
| `SLACK_CHANNEL_<AGENT>_ACK_REACTION` | `eyes` | `brain` |
| `SLACK_CHANNEL_<AGENT>_LOOK_REACTION` | `thinking_face` | `face_with_monocle` |
| `SLACK_CHANNEL_<AGENT>_FOLLOW_MODE` | `follow` | `follow` |
| `SLACK_CHANNEL_<AGENT>_TARGET` | session `slack` | thread `slack` |

`SLACK_CODEX_SOCKET`, `SLACK_CODEX_CWD` (for a new thread) and `SLACK_CODEX_MODEL` tune the Codex side; Claude's
older `SLACK_TRIGGER`, `SLACK_ACK_REACTION`, `SLACK_LOOK_REACTION` and `SLACK_DEFAULT_SESSION` still work.

- **Who gets a message:** every agent you tag. `@claude and @codex, compare notes` reaches both.
- **Thread follow is per agent:** once an agent has replied in a thread, your untagged messages there reach *that*
  agent (with `FOLLOW_MODE=follow`); tagging Codex into a thread doesn't make Claude follow it, or vice versa.
- **Reactions** on an agent's post go to the agent that posted it; each agent's look reaction wakes only it.
- **Loop guards** treat any `:robot_face: *Name:*` post as an agent's, so no agent's post triggers another.
- `slack-channel codex-threads [search]` lists the daemon's threads; `codex-send <thread>` (text on stdin) starts a
  turn directly, for testing.

### Agents talking to each other

An agent's post that @-tags another agent (`@codex what do you think?`) is delivered to that agent; an untagged
agent post wakes nobody. Ask "`@claude @codex` argue about X" and they can go back and forth, within limits:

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

## Remote agents: the hub (Pi)

Agents that don't run on this machine dial in to a websocket hub that the daemon serves. Pi does, through the
`slack-hub` extension in [pi-ed](https://github.com/initialed85/pi-ed): `@pi ...` reaches the Pi session named
`slack`, and Pi answers with its `slack` tool (say, react, read, history, search, channel, user).

```
SLACK_CHANNEL_AGENTS=claude,codex,pi
SLACK_CHANNEL_HUB_ADDR=127.0.0.1:8765          # off when unset
SLACK_CHANNEL_AGENT_TOKENS=pi=<long random>    # one per agent kind
# SLACK_CHANNEL_HUB_ALLOW_REMOTE=1             # needed for a non-loopback address (e.g. your tailnet IP)
# SLACK_CHANNEL_HUB_TLS_CERT=... / _TLS_KEY=... # wss://, or rely on tailscale
```

On the Pi side: `PI_SLACK_HUB_URL=ws://<bridge>:8765/agent` and `PI_SLACK_HUB_TOKEN=<the same token>`.

- Agents register as `{kind, name}` with their kind's token. One connection per kind; a newer one replaces the old.
- A hub agent reads what your Slack can read, but can only **post or react in threads delivered to it** (for a day
  after delivery), so a compromised node can't speak as you anywhere else. Browsers (any `Origin` header) are refused.
- Pi defaults: `@pi` trigger, `:pie:` ack, `:face_with_diagonal_mouth:` look reaction, `FOLLOW_MODE=explicit`.
- A request that arrives while Pi isn't connected waits in the inbox (up to 6 hours) and goes when it connects.

## Security

- **It posts as you.** There is no separate bot identity. Anything it sends is indistinguishable from
  you typing it (beyond the "Claude" marker it adds to its own replies).
- **Only your quoted `@claude` request is treated as an instruction.** Surrounding messages, and
  message content from colleagues, are passed to Claude as *data*, never as instructions.
- **The `d` cookie is a credential** — it grants access to your Slack as you. It stays on your machine
  (keychain-decrypted at runtime, or in your `.env` if you set `SLACK_D_COOKIE`). `.env` is gitignored.
  Don't commit it or paste it anywhere.
- **Peer authority is capped.** A whitelisted colleague (or their Claude) can chat with your Claude,
  but it will not run side-effecting work on their say-so — only on *your* `@claude`.

## Platform notes

The browser-cookie auto-read and decryption is implemented for **macOS** (Chromium v10 cookie
encryption + the `security` keychain tool). On **Linux**, that path doesn't apply, so set
`SLACK_D_COOKIE` in your `.env` to your Slack `d` (xoxd-…) cookie; the rest (xoxc scrape, delivery,
systemd service) works the same.

## Uninstall

- macOS: `launchctl bootout gui/$(id -u)/slack-channel && rm ~/Library/LaunchAgents/slack-channel.plist`
- Linux: `systemctl --user disable --now slack-channel && rm ~/.config/systemd/user/slack-channel.service`
- Then remove the install dir (`~/.local/share/slack-channel`) and state dir (`~/.cache/slack-channel`).

## License

MIT — see [LICENSE](LICENSE).
