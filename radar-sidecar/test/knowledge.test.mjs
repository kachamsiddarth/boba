import assert from "node:assert/strict";
import { createServer } from "node:http";
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { once } from "node:events";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { Knowledge, isInvalidParams } from "../dist/knowledge.js";
import { Ollama, Transformers, prefix, profile, parseVector } from "../dist/embeddings.js";
import { Storage } from "../dist/storage.js";

const code = (number) => (error) => error?.code === number;
const vector = (axis) => Array.from({ length: 768 }, (_, index) => Number(index === axis));
const wire = (axis) => {
  const bytes = Buffer.alloc(3072);
  bytes.writeFloatLE(1, axis * 4);
  return bytes.toString("base64");
};
const config = (dataDir, extra = {}) => ({ provider: "ollama", dataDir, modelDir: "", ollamaEndpoint: "", ...extra });
const entry = (id, axis) => ({ id, index: axis, documentId: id, repositoryId: "repo",
  sourcePath: "fixture.txt", content: id, label: id });

function temporary(t) {
  const path = mkdtempSync(join(tmpdir(), "boba-radar-"));
  t.after(() => rmSync(path, { recursive: true, force: true }));
  return path;
}

async function fixture(t) {
  let digest = "a".repeat(64);
  let mode = "valid";
  const received = [];
  const server = createServer(async (req, res) => {
    if (req.url === "/api/tags") {
      res.end(JSON.stringify({ models: mode === "missing" ? [] :
        [{ name: "nomic-embed-text:latest", digest, details: { format: "gguf" } }] }));
    } else if (req.url === "/api/embed") {
      try {
        const parts = [];
        for await (const item of req) parts.push(item);
        const body = JSON.parse(Buffer.concat(parts));
        received.push(body);
        if (mode === "stall") return;
        if (mode === "runner error") { res.writeHead(500).end("private runner diagnostic"); return; }
        res.end(JSON.stringify({ model:body.model, embeddings:body.input.map((item) =>
          mode === "broken" ? [1,2] : vector(item.includes("whale") ? 2 : 1)) }));
      } catch { res.destroy(); }
    } else { res.writeHead(404).end(); }
  }).listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => { server.closeAllConnections(); server.close(); });
  return {
    endpoint:"http://127.0.0.1:"+server.address().port, received,
    mode(value) { mode = value; }, rotate() { digest = "b".repeat(64); },
  };
}

test("profile validation, prefixes, vector encoding and path/provider selection", async (t) => {
  assert.throws(() => profile("ollama","model","invalid"),code(-32103));
  assert.equal(prefix("a",false),"search_document: a");
  assert.equal(prefix("search_query: a",true),"search_query: a");
  assert.throws(() => prefix("search_query: a",false),code(-32111));
  assert.throws(() => prefix("search_query: search_query: a",true),code(-32111));
  assert.throws(() => parseVector(Buffer.alloc(3072).toString("base64")),code(-32103));
  assert.throws(() => parseVector("AQ=="),code(-32103));
  assert.throws(() => new Ollama("http://example.invalid:11434"),code(-32101));
  const path = temporary(t);
  assert.throws(() => new Knowledge(config(path,{provider:"unknown"})),isInvalidParams);
  const missing = new Transformers(path);
  await assert.rejects(() => missing.inspect(new AbortController().signal),code(-32104));
});

test("local Ollama readiness, malformed replies and cancellation", { timeout:5000 }, async (t) => {
  const peer = await fixture(t);
  const ollama = new Ollama(peer.endpoint);
  const signal = new AbortController().signal;
  assert.equal((await ollama.inspect(signal)).dimensions,768);
  await ollama.embed(["whale"],true,signal);
  assert.equal(peer.received[0].truncate,false);
  assert.deepEqual(peer.received[0].input,["search_query: whale"]);
  peer.mode("missing");
  await assert.rejects(() => ollama.inspect(signal),code(-32102));
  peer.mode("broken");
  await assert.rejects(() => ollama.embed(["whale"],false,signal),code(-32103));
  peer.mode("runner error");
  await assert.rejects(() => ollama.embed(["whale"],false,signal),code(-32112));
  peer.mode("stall");
  await assert.rejects(() => ollama.embed(["whale"],false,AbortSignal.timeout(200)), { name: "TimeoutError" });
  const dead = createServer().listen(0,"127.0.0.1");
  await once(dead,"listening");
  const port=dead.address().port;
  await new Promise((resolve) => dead.close(resolve));
  await assert.rejects(() => new Ollama("http://127.0.0.1:"+port).inspect(signal),code(-32101));
});

test("SQLite persistence, constraints, profile isolation, filtering and corruption", (t) => {
  const path = temporary(t);
  const active = profile("ollama","model","a".repeat(64));
  const other = profile("ollama","model","b".repeat(64));
  const first = new Storage(path), second = new Storage(path);
  try {
    assert.deepEqual(first.health(),{status:"ok"});
    first.ensure("docs",active);
    assert.throws(() => second.ensure("docs",other),code(-32105));
    first.put("docs",active,entry("bicycle",1),wire(1));
    second.put("docs",active,entry("whale",2),wire(2));
    assert.throws(() => first.put("docs",active,entry("bicycle",1),wire(1)),code(-32108));
    assert.throws(() => first.put("docs",active,entry("invalid",1),"bad"),code(-32103));
  } finally { first.close(); second.close(); }
  const reopened = new Storage(path);
  try {
    assert.equal(reopened.get("docs","bicycle").chunk.sourcePath,"fixture.txt");
    assert.deepEqual(reopened.search("docs",active,wire(1),{},2).matches.map((match) => match.chunk.id),["bicycle","whale"]);
    assert.deepEqual(reopened.search("docs",active,wire(1),{label:"whale"},2).matches.map((match) => match.chunk.id),["whale"]);
    assert.throws(() => reopened.search("docs",other,wire(1),{},2),code(-32105));
    assert.equal(reopened.delete("docs","bicycle").deleted,1);
    assert.throws(() => reopened.get("docs","bicycle"),code(-32107));
  } finally { reopened.close(); }
  assert.throws(() => new Storage("./relative").health(),code(-32106));
  mkdirSync(join(path,"checkout",".git"),{recursive:true});
  assert.throws(() => new Storage(join(path,"checkout","data")).health(),code(-32106));
  const corrupt = temporary(t);
  writeFileSync(join(corrupt,"radar.sqlite"),"bad database");
  const engine = new Knowledge(config(corrupt));
  return assert.rejects(() => engine.call("storage.health",{},new AbortController().signal),code(-32106));
});

test("provider digest changes cannot mix vectors in an existing collection", async (t) => {
  const peer = await fixture(t);
  const engine = new Knowledge(config(temporary(t),{ollamaEndpoint:peer.endpoint}));
  const signal = new AbortController().signal;
  try {
    await engine.call("storage.ensure",{collection:"docs"},signal);
    peer.rotate();
    await assert.rejects(() => engine.call("storage.put",{collection:"docs",chunk:entry("whale",2)},signal),code(-32105));
    await assert.rejects(() => engine.call("storage.get",{collection:"docs",id:"whale"},signal),code(-32107));
    await assert.rejects(() => engine.call("storage.health",{path:"../outside"},signal),isInvalidParams);
  } finally { engine.close(); }
});
