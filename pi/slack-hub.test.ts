// node --experimental-strip-types --test pi/slack-hub.test.ts (needs the pi packages resolvable, e.g. inside pi-ed)
import assert from "node:assert/strict";
import { test } from "node:test";

import { existsSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { createSlackHub, type HubFile, resolveAttachments, saveHubFile, uploadArgs } from "./slack-hub.ts";

/** Stands in for the global WebSocket: records what is sent and lets the test play the hub. */
class FakeSocket {
  static last: FakeSocket | undefined;
  static count = 0;
  sent: any[] = [];
  closed = false;
  private listeners = new Map<string, ((ev: any) => void)[]>();
  url: string;
  constructor(url: string) {
    this.url = url;
    FakeSocket.last = this;
    FakeSocket.count++;
  }
  addEventListener(type: string, cb: (ev: any) => void) {
    this.listeners.set(type, [...(this.listeners.get(type) ?? []), cb]);
  }
  send(data: string) {
    this.sent.push(JSON.parse(data));
  }
  close() {
    this.closed = true;
    this.fire("close", {});
  }
  fire(type: string, ev: any) {
    for (const cb of this.listeners.get(type) ?? []) cb(ev);
  }
  hub(msg: unknown) {
    this.fire("message", { data: JSON.stringify(msg) });
  }
}

function fakePi(name: string | undefined) {
  const sent: any[] = [];
  return { name, sent, getSessionName() { return this.name; }, sendMessage(message: any, options: any) { sent.push({ message, options }); } };
}

function setup(session: string | undefined, filesDir?: string) {
  FakeSocket.last = undefined;
  FakeSocket.count = 0;
  const pi = fakePi(session);
  const hub = createSlackHub(pi as any, { url: "ws://hub/agent", token: "s3cret", filesDir, WebSocketImpl: FakeSocket as any });
  return { pi, hub };
}

test("inert without a hub URL and token", () => {
  const hub = createSlackHub(fakePi("slack") as any, { url: "", token: "" });
  assert.equal(hub.enabled, false);
});

test("connects only for the slack session, and follows a rename", () => {
  const { pi, hub } = setup("other");
  hub.sync();
  assert.equal(FakeSocket.count, 0);
  pi.name = "slack";
  hub.sync();
  const sock = FakeSocket.last!;
  sock.fire("open", {});
  assert.deepEqual(sock.sent[0], { type: "register", kind: "pi", name: "slack", token: "s3cret" });
  pi.name = "renamed";
  hub.sync();
  assert.equal(sock.closed, true);
  hub.disconnect();
});

test("registers as PI_SLACK_HUB_KIND's kind when given one", () => {
  const pi = fakePi("augie");
  const hub = createSlackHub(pi as any, { url: "ws://hub/agent", token: "s3cret", session: "augie", kind: "augpi", filesDir: mkdtempSync(join(tmpdir(), "slack-hub-")), WebSocketImpl: FakeSocket as any });
  hub.sync();
  const sock = FakeSocket.last!;
  sock.fire("open", {});
  assert.deepEqual(sock.sent[0], { type: "register", kind: "augpi", name: "augie", token: "s3cret" });
  hub.disconnect();
});

test("injects requests as a triggered follow-up", () => {
  const { pi, hub } = setup("slack");
  hub.sync();
  const sock = FakeSocket.last!;
  sock.fire("open", {});
  sock.hub({ type: "registered" });
  sock.hub({ type: "request", id: "r1", text: "look at this", meta: { channel: "C1", ts: "1.2" } });
  assert.equal(pi.sent.length, 1);
  assert.equal(pi.sent[0].message.customType, "slack-request");
  assert.equal(pi.sent[0].message.content, "look at this");
  assert.deepEqual(pi.sent[0].options, { triggerTurn: true, deliverAs: "steer" });
  hub.disconnect();
});

test("round-trips calls, and fails them cleanly when not connected", async () => {
  const { hub } = setup("slack");
  assert.match((await hub.call("say", {})).error ?? "", /not connected/);
  hub.sync();
  const sock = FakeSocket.last!;
  sock.fire("open", {});
  sock.hub({ type: "registered" });
  const p = hub.call("say", { channel: "C1", thread_ts: "1.2", text: "hi" });
  const sent = sock.sent.at(-1);
  assert.equal(sent.tool, "say");
  sock.hub({ type: "result", id: sent.id, text: "sent 1.3" });
  assert.equal((await p).text, "sent 1.3");
  const pending = hub.call("read", {});
  sock.close();
  assert.match((await pending).error ?? "", /closed/);
  hub.disconnect();
});

test("upload args: reads the file, base64s it, and guesses the MIME type", async () => {
  const dir = mkdtempSync(join(tmpdir(), "slack-hub-"));
  const f = join(dir, "meme.PNG");
  writeFileSync(f, "png bytes");
  const a = await uploadArgs({ path: f, channel: "C1", thread_ts: "1.2", comment: "look" });
  assert.equal(a.filename, "meme.PNG");
  assert.equal(a.mime_type, "image/png");
  assert.equal(Buffer.from(String(a.data), "base64").toString(), "png bytes");
  assert.equal(a.channel, "C1");
  assert.equal(a.comment, "look");
  assert.equal("path" in a, false);
  const b = await uploadArgs({ path: f, filename: "x.bin", mime_type: "application/x-thing" });
  assert.equal(b.filename, "x.bin");
  assert.equal(b.mime_type, "application/x-thing");
  await assert.rejects(uploadArgs({}), /needs path/);
  await assert.rejects(uploadArgs({ path: dir }), /isn't a file/);
});

const b64 = (s: string) => Buffer.from(s).toString("base64");
const hubFile = (id: string, name: string, mime: string, body: string): HubFile => ({ id, name, mime_type: mime, size: body.length, data: b64(body) });
const tick = () => new Promise((r) => setTimeout(r, 0));

test("a live request's image goes to the model as an image part; its other attachments as saved-file lines", async () => {
  const dir = mkdtempSync(join(tmpdir(), "slack-hub-files-"));
  const { pi, hub } = setup("slack", dir);
  hub.sync();
  const sock = FakeSocket.last!;
  sock.fire("open", {});
  sock.hub({ type: "registered" });
  const text = [
    "look at this",
    '  [attachment "shot.png" (image/png, 9 bytes) {{slack-file F0LIVE001 image/png shot.png}}]',
    '  [attachment "old.jpg" (image/jpeg, 7 bytes) {{slack-file F0CTX0001 image/jpeg old.jpg}}]',
    '  [attachment "spec.pdf" (application/pdf, 3 bytes) {{slack-file F0PDF0001 application/pdf spec.pdf}}]',
  ].join("\n");
  sock.hub({ type: "request", id: "r1", text, meta: { channel: "C1", ts: "1.2" }, files: [hubFile("F0LIVE001", "shot.png", "image/png", "png bytes")] });
  // the context image is fetched through the hub's file tool, not handed over as a link
  await tick();
  const fileCall = sock.sent.find((m) => m.type === "call");
  assert.deepEqual({ tool: fileCall.tool, args: fileCall.args }, { tool: "file", args: { id: "F0CTX0001" } });
  assert.equal(sock.sent.filter((m) => m.type === "call").length, 1, "only images are fetched, and not the inline one");
  sock.hub({ type: "result", id: fileCall.id, text: "ok", file: hubFile("F0CTX0001", "old.jpg", "image/jpeg", "jpeg!!!") });
  await hub.idle();

  assert.equal(pi.sent.length, 1);
  const content = pi.sent[0].message.content;
  assert.ok(Array.isArray(content));
  assert.deepEqual(content[1], { type: "image", data: b64("png bytes"), mimeType: "image/png" });
  assert.equal(content.length, 2);
  const body = content[0].text as string;
  assert.match(body, /\[image "shot.png" \(F0LIVE001\): attached to this message as an image\]/);
  const saved = join(dir, "F0CTX0001-old.jpg");
  assert.ok(body.includes(`[image "old.jpg" saved to ${saved}; open it only if the task needs it]`), body);
  assert.equal(readFileSync(saved, "utf8"), "jpeg!!!");
  assert.match(body, /\[attachment "spec.pdf" \(application\/pdf, F0PDF0001\): not saved; action=file id=F0PDF0001 saves it\]/);
  assert.doesNotMatch(body, /slack-file/);
  assert.deepEqual(pi.sent[0].options, { triggerTurn: true, deliverAs: "steer" });
  hub.disconnect();
});

test("read/history/search images become saved-file lines, never image parts", async () => {
  const dir = mkdtempSync(join(tmpdir(), "slack-hub-files-"));
  const fetched: string[] = [];
  const fetchFile = async (id: string) => {
    fetched.push(id);
    if (id === "F0BAD0001") throw new Error("file_not_found");
    return hubFile(id, "a b.png", "image/png", "img");
  };
  const text = [
    '[Mon 10:00] Ed: pics',
    '  [attachment "a b.png" (image/png, 3 bytes) {{slack-file F0IMG0001 image/png a_b.png}}]',
    '  [attachment "a b.png" (image/png, 3 bytes) {{slack-file F0IMG0001 image/png a_b.png}}]',
    '  [attachment "gone.png" (image/png, 3 bytes) {{slack-file F0BAD0001 image/png gone.png}}]',
    '  [attachment "huge.mov" (video/quicktime, F0BIG0001, 99 bytes): too big to fetch]',
  ].join("\n");
  const out = await resolveAttachments(text, fetchFile, { dir });
  assert.deepEqual(fetched, ["F0IMG0001", "F0BAD0001"], "each image once");
  const path = join(dir, "F0IMG0001-a_b.png");
  assert.equal(out.split(`[image "a_b.png" saved to ${path}; open it only if the task needs it]`).length, 3);
  assert.ok(existsSync(path));
  assert.match(out, /\[image "gone.png" \(F0BAD0001\): not saved \(file_not_found\); action=file id=F0BAD0001 to try again\]/);
  assert.match(out, /too big to fetch/);
  // already saved: reused, not fetched again
  fetched.length = 0;
  await resolveAttachments(text, fetchFile, { dir });
  assert.deepEqual(fetched, ["F0BAD0001"]);
  // no markers: untouched
  assert.equal(await resolveAttachments("plain", fetchFile, { dir }), "plain");
});

test("saveHubFile keeps names to a safe <id>-<name> inside the folder", async () => {
  const dir = mkdtempSync(join(tmpdir(), "slack-hub-files-"));
  const path = await saveHubFile(hubFile("F0X000001", "../../.bashrc", "text/plain", "hi"), join(dir, "new", "sub"));
  assert.equal(path, join(dir, "new", "sub", "F0X000001-_.._.bashrc"));
  assert.equal(readFileSync(path, "utf8"), "hi");
});

test("fetchFile asks the hub's file tool and passes errors through", async () => {
  const { hub } = setup("slack");
  hub.sync();
  const sock = FakeSocket.last!;
  sock.fire("open", {});
  sock.hub({ type: "registered" });
  const p = hub.fetchFile("F0IMG0001");
  const sent = sock.sent.at(-1);
  assert.deepEqual([sent.tool, sent.args], ["file", { id: "F0IMG0001" }]);
  sock.hub({ type: "result", id: sent.id, file: hubFile("F0IMG0001", "x.png", "image/png", "x") });
  assert.equal((await p).name, "x.png");
  const q = hub.fetchFile("F0NOPE001");
  sock.hub({ type: "result", id: sock.sent.at(-1).id, error: "file F0NOPE001: file_not_found" });
  await assert.rejects(q, /file_not_found/);
  hub.disconnect();
});
