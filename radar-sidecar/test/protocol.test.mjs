import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { once } from "node:events";
import { createInterface } from "node:readline";
import { fileURLToPath } from "node:url";
import { test } from "node:test";

const entry = fileURLToPath(new URL("../dist/index.js", import.meta.url));
const make = (id, method, params = {}, protocolVersion = 1) =>
  ({ jsonrpc: "2.0", protocolVersion, id, method, params });

function peer(t) {
  const child = spawn(process.execPath, [entry], { stdio: ["pipe", "pipe", "pipe"] });
  const exit = once(child, "exit");
  t.after(() => { if (child.exitCode === null) child.kill(); });
  const lines = createInterface({ input: child.stdout })[Symbol.asyncIterator]();
  let diagnostics = "";
  child.stderr.on("data", (data) => { diagnostics += data; });
  return {
    send: (value) => child.stdin.write(JSON.stringify(value) + "\n"),
    raw: (value) => child.stdin.write(value),
    read: async () => JSON.parse((await lines.next()).value),
    eof: () => child.stdin.end(),
    exit,
    diagnostics: () => diagnostics,
  };
}

test("readiness, health, out-of-order replies, cancellation and shutdown", { timeout: 8000 }, async (t) => {
  const p = peer(t);
  p.send(make("1", "system.ping"));
  assert.equal((await p.read()).error.code, -32000);
  p.send(make("2", "system.handshake"));
  assert.equal((await p.read()).result.protocolVersion, 1);
  p.send(make("3", "system.health"));
  assert.deepEqual((await p.read()).result, { status: "ok" });
  p.send(make("4", "diagnostic.delay", { milliseconds: 5000 }));
  p.send(make("5", "system.ping"));
  assert.equal((await p.read()).id, "5");
  p.send({ jsonrpc: "2.0", protocolVersion: 1, method: "$/cancelRequest", params: { id: "4" } });
  const cancelled = await p.read();
  assert.equal(cancelled.id, "4");
  assert.equal(cancelled.error.code, -32800);
  p.send(make("6", "system.shutdown"));
  assert.deepEqual((await p.read()).result, { stopped: true });
  assert.deepEqual(await p.exit, [0, null]);
});

test("malformed input and diagnostics stay off stdout", { timeout: 8000 }, async (t) => {
  const p = peer(t);
  p.raw("{bad\n");
  assert.equal((await p.read()).error.code, -32700);
  p.send(make(undefined, "system.health"));
  assert.equal((await p.read()).error.code, -32600);
  p.send(make("1", "system.handshake", {}, 7));
  assert.equal((await p.read()).error.code, -32001);
  p.send(make("2", "system.handshake", { unexpected: true }));
  assert.equal((await p.read()).error.code, -32602);
  p.send(make("3", "other"));
  assert.equal((await p.read()).error.code, -32601);
  p.send(make("3", "system.handshake"));
  assert.equal((await p.read()).id, null);
  p.send(make("4", "system.handshake"));
  assert.equal((await p.read()).success, true);
  p.eof();
  assert.deepEqual(await p.exit, [0, null]);
  assert.match(p.diagnostics(), /malformed input/);
});

test("oversized frames stop the peer", { timeout: 8000 }, async (t) => {
  const p = peer(t);
  p.raw("x".repeat(16 * 1024 + 1));
  assert.deepEqual(await p.exit, [1, null]);
});
