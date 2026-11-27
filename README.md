# slack-channel

> **This is the `codex-wsl` side branch**, for people running **OpenAI Codex CLI on Windows via WSL**. It is not
> merged to `main` and isn't meant to be. Install from this branch (see [Windows (WSL) + Codex](#windows-wsl--codex));
> everything else below works as on `main`.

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
| `SLACK_RUNTIME` | `claude-code` | Which agent does the work: `claude-code` or `codex`. See [Runtimes](#runtimes-claude-code-or-codex). |
| `SLACK_DEFAULT_SESSION` | `slack` | Name of the Claude Code session (or, with `codex`, the Codex thread) a plain `@claude` routes to. |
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
slack-channel history <channel> [limit]     # a channel's latest messages, oldest first
slack-channel upload <channel> <thread_ts> <file> [comment]
slack-channel members <channel>
slack-channel claim <channel> <ts>          # take a piece of work (e.g. a CI Doctor post) for your Claude; exits non-zero if someone else has it
slack-channel daemon                         # run the listener in the foreground
```

**Claiming work.** When several people's Claudes watch the same channel, `claim` stops two of them doing the same
job. It reacts with :raising_hand:, waits `SLACK_CLAIM_SETTLE` (15s) for anyone racing it, and keeps the claim only if
it's first in Slack's list of reactors (everyone reads the same list, so they all agree who won); a loser takes its
reaction back. If the message already has someone else's :raising_hand:, it backs off without reacting. Claims are
per Slack account, so two sessions of yours can't tell each other apart this way. It's a courtesy protocol, not a
lock: a Claude that dies after claiming leaves its hand up, so take a stale :raising_hand: down by hand.

`<channel>` can also be a user id (`U…`): it means your DM with that person. Set `SLACK_CHANNEL_SHOW_TS=1`
to have `read`/`history` print each message's `ts`, ready for `edit`/`delete`.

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

## Runtimes: Claude Code or Codex

`SLACK_RUNTIME` picks the agent the daemon hands requests to:

- **`claude-code`** (default): delivery into a running interactive Claude Code session, as described above.
  Claude replies with `slack-channel say`.
- **`codex`**: the daemon starts **one long-running `codex app-server`** and owns it, talking Codex's JSON-RPC
  protocol over the child's stdin/stdout. Each target (`@claude`, `@claude:<name>`) gets its own Codex thread,
  remembered in `codex-threads.json` in the state dir, so context carries from one request to the next and
  across restarts. Each request becomes a new turn; when the turn finishes, the daemon posts Codex's final message
  into the Slack thread (marked as Claude, like any reply from the bridge) and reacts 👍. If Codex answers
  exactly `NO_REPLY` (e.g. an untagged follow-up that wasn't for it), nothing is posted. If the process dies, the
  next request starts a fresh one and resumes the thread. One turn runs at a time per thread; later requests wait.

Why the app-server and not the alternatives: `codex exec` per request pays Codex's startup (config, MCP servers,
auth) every time and has to find the right session to resume by itself; pasting into an interactive Codex in tmux
depends on screen-scraping a TUI and can't tell when a turn has finished. The app-server is the interface Codex's own
IDE integrations use: it says exactly when a turn ends and what the answer was. And because the daemon posts the
answer itself, Codex needs neither network access nor your Slack cookie, so its default `workspace-write` sandbox
is fine. (Codex can still run `slack-channel read` to see more of a thread if you give its sandbox network access.)

The app-server is marked experimental by OpenAI and its protocol may move; this was built against codex-cli 0.172.
To check your installed Codex still speaks it: `cd go && SLACK_CODEX_LIVE=1 go test -run CodexLive ./...` (two
short turns, costs a few tokens).

## Windows (WSL) + Codex

Step by step, for running the bridge with Codex inside Ubuntu on Windows. Everything below is typed in the
**Ubuntu** terminal unless it says PowerShell. (Written on a Mac; WSL itself is untested so far — tell us what
breaks.)

1. **Ubuntu in WSL.** In PowerShell: `wsl --install -d Ubuntu`, reboot if asked, open "Ubuntu" from the Start
   menu and create your Linux user.
2. **Turn on systemd** (so the bridge can run in the background). In Ubuntu:

   ```sh
   sudo tee /etc/wsl.conf >/dev/null <<'EOF'
   [boot]
   systemd=true
   EOF
   ```

   Then in PowerShell `wsl --shutdown`, and reopen Ubuntu. Check: `systemctl --user status` prints a tree, not an
   error. (If `/etc/wsl.conf` already has other settings, add the two lines with `sudo nano /etc/wsl.conf` instead.)
3. **Tools.** `sudo apt update && sudo apt install -y git curl build-essential`, then Go:
   `sudo snap install go --classic` (any Go from 1.21 up fetches the right version by itself).
4. **Codex, signed in.** If you haven't already: install Node (`sudo apt install -y nodejs npm`, or nvm), then
   `npm install -g @openai/codex`, run `codex` once and sign in, then quit it. Make sure `codex --version` works in
   a fresh terminal.
5. **Install the bridge from this branch:**

   ```sh
   curl -fsSL https://raw.githubusercontent.com/initialed85/slack-channel/codex-wsl/install.sh | SLACK_CHANNEL_REF=codex-wsl bash
   ```

   It clones into `~/.local/share/slack-channel`, builds, creates `~/.local/share/slack-channel/.env` (readable
   only by you) and starts a `systemd --user` service. It will complain it can't sign in to Slack yet; that's next.
6. **Your Slack cookie.** The bridge signs in as you with your browser's Slack `d` cookie. On Windows it can't read
   it by itself, so copy it once by hand:
   - In Chrome or Edge on Windows, open your workspace at `https://<workspace>.slack.com` (signed in).
   - Press F12 → **Application** tab → **Cookies** → `https://app.slack.com` (or any `slack.com` entry) → the row
     named **`d`**. Copy its **Value** (it starts `xoxd-` and contains things like `%2F`; leave "Show URL-decoded"
     unticked).
   - Back in Ubuntu: `nano ~/.local/share/slack-channel/.env`, and set (uncomment) these lines:

     ```
     SLACK_WORKSPACE=<workspace>        # the X in X.slack.com
     SLACK_D_COOKIE=xoxd-...            # paste the value here
     SLACK_RUNTIME=codex
     SLACK_CODEX_CWD=/home/<you>/code   # the folder Codex should work in
     ```

     Save with Ctrl+O, Enter, Ctrl+X. Paste it in the editor like this, not on a command line, so it doesn't end up
     in your shell history. The cookie lasts about a year (until you sign out of Slack in that browser); when the
     bridge's log says the cookie is stale, repeat this step.
   - Check the file is private: `ls -l ~/.local/share/slack-channel/.env` should start `-rw-------`
     (if not: `chmod 600 ~/.local/share/slack-channel/.env`).
7. **Restart and watch:** `systemctl --user restart slack-channel`, then `journalctl --user -u slack-channel -f`.
   In Slack, DM yourself `@claude hello`. You should see 👀 on your message, then a reply in the thread and a 👍.
   If the log says it can't find `codex`, set `SLACK_CODEX_BIN` in `.env` to the output of `which codex`.

Things to know on WSL:

- **Ubuntu has to be running.** Windows stops WSL a little while after you close the last Ubuntu window, and the
  bridge stops with it. Keep an Ubuntu window open (minimised is fine) while you want it to answer. Requests sent
  while it's off are picked up within a minute of it starting again, if it was off for less than about two hours.
- **What Codex can touch** is set by `SLACK_CODEX_SANDBOX` (default `workspace-write`: it can edit files under
  `SLACK_CODEX_CWD`, no network). Nobody is at a terminal to approve anything, so Codex never asks; it just works
  inside that sandbox. Loosen it only if you understand that a Slack message would then be enough to run anything
  on your machine.
- **Security still applies:** everything it posts is posted **as you** (marked as Claude), and anyone who gets your
  `d` cookie can use Slack as you. Read [Security](#security).
- To stop it: `systemctl --user disable --now slack-channel`.

## Uninstall

- macOS: `launchctl bootout gui/$(id -u)/slack-channel && rm ~/Library/LaunchAgents/slack-channel.plist`
- Linux: `systemctl --user disable --now slack-channel && rm ~/.config/systemd/user/slack-channel.service`
- Then remove the install dir (`~/.local/share/slack-channel`) and state dir (`~/.cache/slack-channel`).

## License

MIT — see [LICENSE](LICENSE).
