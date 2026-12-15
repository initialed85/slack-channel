// node --experimental-strip-types --test pi/slack-hub.test.ts (needs the pi packages resolvable, e.g. inside pi-ed)
import assert from "node:assert/strict";
import { test } from "node:test";

import { mkdtempSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

import { createSlackHub, uploadArgs } from "./slack-hub.ts";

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

function setup(session: string | undefined) {
  FakeSocket.last = undefined;
  FakeSocket.count = 0;
  const pi = fakePi(session);
  const hub = createSlackHub(pi as any, { url: "ws://hub/agent", token: "s3cret", WebSocketImpl: FakeSocket as any });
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
  assert.deepEqual(pi.sent[0].options, { triggerTurn: true, deliverAs: "followUp" });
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
