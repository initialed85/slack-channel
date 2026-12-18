/**
 * Slack, for the Pi session named `slack`: Ed's slack-channel bridge relays `@pi ...` from his Slack to this session,
 * and the `slack` tool answers back (posting as Ed, marked as Pi) and reads Slack.
 *
 * The bridge runs a hub (slack-channel's hub.go) and this extension dials out to it, so Pi can run on another node
 * than the bridge (Ed's home machines, with the bridge on his work laptop). Wire protocol, JSON over one websocket:
 *
 *   -> {type:"register", kind:"pi" (PI_SLACK_HUB_KIND), name:<session name>, token}     <- {type:"registered"} or {type:"error"}
 *   <- {type:"request", id, text, meta, files?}                      a Slack request: injected as a message
 *   -> {type:"call", id, tool, args}                                 <- {type:"result", id, text, error?, file?}
 *
 * Files never come as links (the bridge keeps its token and Slack's private URLs to itself), only as bytes:
 * {id, name, mime_type, size, data (base64)}. A request's `files` are the images on the message it's about; they go
 * to the model as real images. Every other attachment, in the request's context or in read/history/search, is a
 * `{{slack-file <id> <mime> <name>}}` marker: images get fetched (the file tool) and saved under FILES_DIR, and the
 * model is told where, not shown them (the local model is slow at reading images, so only when they're the point).
 *
 * Off unless both PI_SLACK_HUB_URL (ws://host:port/agent, or wss://) and PI_SLACK_HUB_TOKEN are set: no tool, no
 * connection, nothing in the prompt. Only the session whose name is PI_SLACK_SESSION ("slack") connects, and it
 * follows renames. The bridge only lets Pi post or react in threads it delivered to Pi, so this side need not police
 * that. How to reply travels with each request (the bridge appends it), not in the system prompt: AGENTS.md.
 */
import { existsSync } from "node:fs";
import { mkdir, readFile, stat, writeFile } from "node:fs/promises";
import { homedir } from "node:os";
import { basename, extname, join } from "node:path";
import { StringEnum } from "@earendil-works/pi-ai";
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

const REQUEST_TYPE = "slack-request";
const CALL_TIMEOUT_MS = 120_000;
/** The hub refuses anything bigger (hubupload.go maxHubUpload). */
export const MAX_UPLOAD_BYTES = 20 * 1024 * 1024;

const MIME_BY_EXT: Record<string, string> = {
  ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp",
  ".svg": "image/svg+xml", ".pdf": "application/pdf", ".txt": "text/plain", ".md": "text/markdown",
  ".json": "application/json", ".csv": "text/csv", ".html": "text/html", ".mp4": "video/mp4", ".zip": "application/zip",
};

/** Where attachments are saved unless the file action is given a dir. */
export const FILES_DIR = join(homedir(), ".cache", "slack-channel", "slack-files");
/** At most this many images are fetched for one result; the rest are listed by id. */
export const MAX_AUTO_SAVE = 40;

/** One file's bytes from the hub (hubfiles.go hubFile). */
export interface HubFile {
  id: string;
  name: string;
  mime_type: string;
  size: number;
  data: string;
}

/** Letters, digits, dot, dash and underscore, and no leading dot: as the bridge names files. */
export const safeName = (name: string): string => name.replace(/[^A-Za-z0-9._-]+/g, "_").replace(/^\.+/, "") || "file";

const expandHome = (p: string): string => (p === "~" ? homedir() : p.startsWith("~/") ? join(homedir(), p.slice(2)) : p);

const savePath = (dir: string, id: string, name: string) => join(dir, `${safeName(id)}-${safeName(name)}`);

/** Writes a hub file to dir as <id>-<name>, and returns the path. */
export async function saveHubFile(f: HubFile, dir = FILES_DIR): Promise<string> {
  const d = expandHome(dir);
  await mkdir(d, { recursive: true });
  const path = savePath(d, f.id, f.name);
  await writeFile(path, Buffer.from(f.data, "base64"));
  return path;
}

const markerRe = () => /\[attachment [^\n]*?\{\{slack-file (\S+) (\S+) (\S+)\}\}\]/g;

/**
 * Rewrites the bridge's attachment markers for the model. Images are saved on this machine (fetched once; a file
 * already in dir is reused) and the line says where, so the model can open one if the task needs it; other files
 * are listed with how to save them. Images in `inline` were handed to the model with the message, so their line
 * just says so.
 */
export async function resolveAttachments(
  text: string,
  fetchFile: (id: string) => Promise<HubFile>,
  opts: { dir?: string; inline?: Set<string> } = {},
): Promise<string> {
  const dir = expandHome(opts.dir ?? FILES_DIR);
  const inline = opts.inline ?? new Set<string>();
  const saved = new Map<string, { path?: string; error?: string }>();
  const wanted: { id: string; name: string }[] = [];
  for (const [, id, mime, name] of text.matchAll(markerRe())) {
    if (!mime.startsWith("image/") || inline.has(id) || saved.has(id)) continue;
    const path = savePath(dir, id, name);
    if (existsSync(path)) saved.set(id, { path });
    else if (wanted.length < MAX_AUTO_SAVE && !wanted.some((w) => w.id === id)) wanted.push({ id, name });
  }
  for (let i = 0; i < wanted.length; i += 4) {
    await Promise.all(
      wanted.slice(i, i + 4).map(async ({ id }) => {
        try {
          saved.set(id, { path: await saveHubFile(await fetchFile(id), dir) });
        } catch (e) {
          saved.set(id, { error: (e as Error).message });
        }
      }),
    );
  }
  return text.replace(markerRe(), (_line, id: string, mime: string, name: string) => {
    if (!mime.startsWith("image/")) return `[attachment "${name}" (${mime}, ${id}): not saved; action=file id=${id} saves it]`;
    if (inline.has(id)) return `[image "${name}" (${id}): attached to this message as an image]`;
    const s = saved.get(id);
    if (s?.path) return `[image "${name}" saved to ${s.path}; open it only if the task needs it]`;
    if (s?.error) return `[image "${name}" (${id}): not saved (${s.error}); action=file id=${id} to try again]`;
    return `[image "${name}" (${id}): not saved (too many in one result); action=file id=${id} saves it]`;
  });
}

/** Turns the tool's upload args (a local path) into the hub's: the file's bytes as base64, its name and MIME type. */
export async function uploadArgs(args: Record<string, unknown>): Promise<Record<string, unknown>> {
  const { path, filename, mime_type, ...rest } = args as { path?: string; filename?: string; mime_type?: string };
  if (!path) throw new Error("upload needs path (a local file)");
  const st = await stat(path);
  if (!st.isFile()) throw new Error(`${path} isn't a file`);
  if (st.size > MAX_UPLOAD_BYTES) throw new Error(`${path} is over ${MAX_UPLOAD_BYTES / 1024 / 1024} MB`);
  const name = filename || basename(path);
  const mime = mime_type || MIME_BY_EXT[extname(name).toLowerCase()] || "application/octet-stream";
  return { ...rest, filename: name, mime_type: mime, data: (await readFile(path)).toString("base64") };
}

/** A narrower Pi (PI_SLACK_HUB_KIND other than "pi", e.g. augpi) may only answer in threads it was sent. */
const NARROW_ACTIONS = ["say", "upload", "react", "read"] as const;
const NarrowParams = Type.Object({
  action: StringEnum(NARROW_ACTIONS, {
    description: "say: reply in the thread. upload: attach a local file to it. react: emoji on a message in it. read: the thread you were sent",
  }),
  channel: Type.Optional(Type.String({ description: "Channel id from the request" })),
  thread_ts: Type.Optional(Type.String({ description: "say/upload: the thread to post in" })),
  path: Type.Optional(Type.String({ description: "upload: local file to attach (max 20 MB)" })),
  filename: Type.Optional(Type.String({ description: "upload: name to show (default: the file's)" })),
  mime_type: Type.Optional(Type.String({ description: "upload: MIME type (default: from the extension)" })),
  comment: Type.Optional(Type.String({ description: "upload: message to post with the file" })),
  ts: Type.Optional(Type.String({ description: "react: the message; read: the thread" })),
  text: Type.Optional(Type.String({ description: "say: the reply" })),
  emoji: Type.Optional(Type.String({ description: "react: emoji name, e.g. +1" })),
  limit: Type.Optional(Type.Number({ description: "read: how many" })),
});

const Params = Type.Object({
  action: StringEnum(["say", "upload", "react", "read", "history", "search", "channel", "user", "file"] as const, {
    description:
      "say: reply in a thread. upload: attach a local file (image, PDF...) to a thread. react: emoji on a message. read: a thread. history: a channel. search: messages. channel/user: look up ids. file: save an attachment (by its F... id, from read/history/search) to a folder on this machine",
  }),
  channel: Type.Optional(Type.String({ description: "Channel id, #name or @user (their DM): say, react, read, history" })),
  thread_ts: Type.Optional(Type.String({ description: "say/upload: the thread to post in" })),
  path: Type.Optional(Type.String({ description: "upload: local file to attach (max 20 MB)" })),
  filename: Type.Optional(Type.String({ description: "upload: name to show (default: the file's)" })),
  mime_type: Type.Optional(Type.String({ description: "upload: MIME type (default: from the extension)" })),
  comment: Type.Optional(Type.String({ description: "upload: message to post with the file" })),
  ts: Type.Optional(Type.String({ description: "react: the message; read: the thread" })),
  text: Type.Optional(Type.String({ description: "say: the reply" })),
  emoji: Type.Optional(Type.String({ description: "react: emoji name, e.g. +1" })),
  limit: Type.Optional(Type.Number({ description: "read/history/search: how many" })),
  before: Type.Optional(Type.String({ description: "history/search: ts, date (2026-12-01), or age (7d)" })),
  after: Type.Optional(Type.String({ description: "history/search: ts, date, or age" })),
  all: Type.Optional(Type.Boolean({ description: "history: everything in range" })),
  query: Type.Optional(Type.String({ description: "search: the query; user: name, @handle or email" })),
  in: Type.Optional(Type.String({ description: "search: channel" })),
  from: Type.Optional(Type.String({ description: "search: user" })),
  name: Type.Optional(Type.String({ description: "channel: name to look up" })),
  id: Type.Optional(Type.String({ description: "file: the attachment's id (F...)" })),
  dir: Type.Optional(Type.String({ description: `file: folder to save it in, as <id>-<name> (default ${FILES_DIR})` })),
});

interface HubMessage {
  type: string;
  id?: string;
  text?: string;
  error?: string;
  meta?: Record<string, string>;
  files?: HubFile[];
  file?: HubFile;
  kind?: string;
  name?: string;
}

export interface SlackHubOptions {
  url?: string;
  token?: string;
  session?: string;
  /** The agent kind to register as (PI_SLACK_HUB_KIND, default "pi"; "augpi" for a second, owner-only Pi). */
  kind?: string;
  /** Where attachments are saved (default FILES_DIR). */
  filesDir?: string;
  /** Injected in tests; defaults to the global WebSocket (Node 22). */
  WebSocketImpl?: typeof WebSocket;
}

export function createSlackHub(pi: ExtensionAPI, options: SlackHubOptions = {}) {
  const url = options.url ?? process.env.PI_SLACK_HUB_URL ?? "";
  const token = options.token ?? process.env.PI_SLACK_HUB_TOKEN ?? "";
  const wanted = options.session ?? process.env.PI_SLACK_SESSION ?? "slack";
  const kind = options.kind ?? process.env.PI_SLACK_HUB_KIND ?? "pi";
  const filesDir = options.filesDir ?? FILES_DIR;
  const WS = options.WebSocketImpl ?? (globalThis as { WebSocket?: typeof WebSocket }).WebSocket;
  const enabled = Boolean(url && token && WS);

  let ws: WebSocket | undefined;
  let registered = false;
  let stopped = true;
  let backoff = 2_000;
  let retry: ReturnType<typeof setTimeout> | undefined;
  let nextId = 1;
  const pending = new Map<string, { resolve: (m: HubMessage) => void; timer: ReturnType<typeof setTimeout> }>();

  const sessionName = (): string | undefined => {
    try {
      return pi.getSessionName() ?? undefined;
    } catch {
      return undefined;
    }
  };

  const failPending = (why: string) => {
    for (const [id, p] of pending) {
      clearTimeout(p.timer);
      p.resolve({ type: "result", id, error: why });
    }
    pending.clear();
  };

  const disconnect = () => {
    stopped = true;
    if (retry) clearTimeout(retry);
    retry = undefined;
    registered = false;
    const old = ws;
    ws = undefined;
    try {
      old?.close();
    } catch {
      /* already closed */
    }
    failPending("disconnected from the Slack hub");
  };

  const scheduleReconnect = () => {
    if (stopped || retry) return;
    retry = setTimeout(() => {
      retry = undefined;
      connect();
    }, backoff);
    (retry as { unref?: () => void }).unref?.();
    backoff = Math.min(backoff * 2, 60_000);
  };

  const inject = (m: HubMessage, content: string | ({ type: "text"; text: string } | { type: "image"; data: string; mimeType: string })[]) => {
    pi.sendMessage(
      { customType: REQUEST_TYPE, content, display: true, details: { id: m.id, ...(m.meta ?? {}) } },
      // steer: a request that lands mid-turn is injected after the current tool call (like typing into a busy
      // session), rather than waiting for the whole turn to finish; idle, it just starts a turn
      { triggerTurn: true, deliverAs: "steer" },
    );
  };

  /** One file's bytes by id, through the hub. */
  const fetchFile = async (id: string): Promise<HubFile> => {
    const res = await call("file", { id });
    if (res.error || !res.file) throw new Error(res.error || "the hub sent no file");
    return res.file;
  };

  // requests with files are handled in order, one at a time (saving attachments takes a moment)
  let queue: Promise<void> = Promise.resolve();
  let queued = 0;
  const onRequest = (m: HubMessage) => {
    const text = m.text ?? "";
    const images = (m.files ?? []).filter((f) => f.mime_type?.startsWith("image/") && f.data);
    if (!images.length && !markerRe().test(text) && queued === 0) {
      inject(m, text);
      return;
    }
    queued++;
    queue = queue
      .then(async () => {
        const body = await resolveAttachments(text, fetchFile, { dir: filesDir, inline: new Set(images.map((f) => f.id)) });
        // the message's own images go to the model as images: they're what it was asked about
        inject(m, images.length ? [{ type: "text", text: body }, ...images.map((f) => ({ type: "image" as const, data: f.data, mimeType: f.mime_type }))] : body);
      })
      .catch(() => inject(m, text))
      .finally(() => {
        queued--;
      });
  };

  function connect() {
    if (!enabled || !WS) return;
    stopped = false;
    const name = sessionName() ?? wanted;
    let sock: WebSocket;
    try {
      sock = new WS(url);
    } catch {
      scheduleReconnect();
      return;
    }
    ws = sock;
    sock.addEventListener("open", () => {
      sock.send(JSON.stringify({ type: "register", kind, name, token }));
    });
    sock.addEventListener("message", (ev: MessageEvent) => {
      let m: HubMessage;
      try {
        m = JSON.parse(String(ev.data));
      } catch {
        return;
      }
      if (m.type === "registered") {
        registered = true;
        backoff = 2_000;
      } else if (m.type === "request") {
        onRequest(m);
      } else if (m.type === "result" && m.id && pending.has(m.id)) {
        const p = pending.get(m.id)!;
        pending.delete(m.id);
        clearTimeout(p.timer);
        p.resolve(m);
      } else if (m.type === "error") {
        // a refused registration is not going to start working on its own; keep retrying slowly in case the
        // bridge is being reconfigured, rather than hammering it
        backoff = 60_000;
      }
    });
    sock.addEventListener("close", () => {
      if (ws !== sock) return;
      ws = undefined;
      registered = false;
      failPending("the Slack hub connection closed");
      scheduleReconnect();
    });
    sock.addEventListener("error", () => {
      /* close follows */
    });
  }

  /** Connect when this is the session the bridge talks to, and drop the connection when it stops being so. */
  const sync = () => {
    if (!enabled) return;
    const isTarget = sessionName() === wanted;
    if (isTarget && stopped) {
      backoff = 2_000;
      connect();
    } else if (!isTarget && !stopped) {
      disconnect();
    }
  };

  const call = (tool: string, args: Record<string, unknown>): Promise<HubMessage> =>
    new Promise((resolve) => {
      if (!ws || !registered) {
        resolve({ type: "result", error: `not connected to the Slack hub (${url}); is this the "${wanted}" session and the bridge up?` });
        return;
      }
      const id = String(nextId++);
      const timer = setTimeout(() => {
        pending.delete(id);
        resolve({ type: "result", id, error: "the Slack hub didn't answer in time" });
      }, CALL_TIMEOUT_MS);
      (timer as { unref?: () => void }).unref?.();
      pending.set(id, { resolve, timer });
      ws.send(JSON.stringify({ type: "call", id, tool, args }));
    });

  /** Settles once every request received so far has been injected (tests). */
  const idle = () => queue;

  return { enabled, kind, sync, disconnect, call, fetchFile, idle, filesDir, isRegistered: () => registered };
}

export default function (pi: ExtensionAPI) {
  const hub = createSlackHub(pi);

  // Registered unconditionally so the surface is the same on every pod; each is a no-op when the hub isn't set up.
  pi.on("session_start", () => hub.sync());
  pi.on("session_info_changed", () => hub.sync());
  pi.on("session_shutdown", () => hub.disconnect());

  if (!hub.enabled) return;
  const narrow = hub.kind !== "pi";

  pi.registerTool({
    name: "slack",
    label: "slack",
    description: narrow
      ? "Ed's Slack, through his slack-channel bridge, for requests Ed sends you from Slack: reply in that thread (posts as Ed, marked as you), attach a file with action=upload, react, or read the thread. Nothing else of Ed's Slack is open to you. To share a file, always use action=upload, never an outside file host."
      :
      "Ed's Slack, through his slack-channel bridge: reply in a thread (posts as Ed, marked as Pi), attach files (images etc.) with action=upload, react, read threads and channels, search, look up channel and user ids, and save attachments with action=file id=F... dir=<folder>. Images in read/history/search results are saved on this machine and the result says where. To share a file, always use action=upload: never put it on an outside file host (catbox, pastebins, imgur...), since those are public.",
    promptSnippet: narrow
      ? "Ed's Slack via his bridge: say/upload/react/read, only in the thread a Slack request came from"
      : "Ed's Slack via his bridge: say/upload/react/read/history/search/channel/user/file",
    parameters: narrow ? NarrowParams : Params,
    async execute(_toolCallId, params) {
      const { action, ...raw } = params as { action: string } & Record<string, unknown>;
      let args = raw;
      if (action === "upload") {
        try {
          args = await uploadArgs(raw);
        } catch (e) {
          return { content: [{ type: "text" as const, text: `error: ${(e as Error).message}` }], details: { action, ok: false } };
        }
      }
      const reply = (text: string, ok: boolean) => ({ content: [{ type: "text" as const, text }], details: { action, ok } });
      if (action === "file") {
        const { id, dir } = raw as { id?: string; dir?: string };
        if (!id) return reply("error: file needs id (an attachment's F... id from read, history or search)", false);
        try {
          const f = await hub.fetchFile(id);
          const path = await saveHubFile(f, dir || hub.filesDir);
          return reply(`saved ${f.id} "${f.name}" (${f.mime_type}, ${f.size} bytes) to ${path}`, true);
        } catch (e) {
          return reply(`error: ${(e as Error).message}`, false);
        }
      }
      const res = await hub.call(action, args);
      if (res.error) return reply(`error: ${res.error}`, false);
      return reply(await resolveAttachments(res.text ?? "", hub.fetchFile, { dir: hub.filesDir }), true);
    },
  });
}
