import assert from "node:assert/strict";
import { createServer } from "node:http";
import { existsSync, mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { once } from "node:events";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { Knowledge, isInvalidParams } from "../dist/knowledge.js";
import { Ollama, Transformers, prefix, profile, parseVector } from "../dist/embeddings.js";
import { Storage } from "../dist/storage.js";
import { hash } from "../dist/chunks.js";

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

test("indexed retrieval ranks repositories with one query embedding and preserves provenance", async (t) => {
  const path = temporary(t);
  const peer = await fixture(t);
  const active = profile("ollama","nomic-embed-text:latest","a".repeat(64),1);
  const generation = "A".repeat(26);
  const [first,second] = [hash("one"),hash("two")].sort();
  const absent = join(path,"uninitialized");
  assert.deepEqual(new Storage(absent).indexedCandidates([first],active,wire(2),{}).candidates,[]);
  assert.equal(existsSync(absent),false);
  const store = new Storage(path);
  t.after(() => store.close());
  for (const repo of [first,second]) store.ensureIndex(repo,active,generation);
  const put = (repo, file, language, axis, line = 1) => {
    const content = file + "\n";
    const doc = hash(file);
    store.replaceFile(repo,active,doc,"",hash(content),file,language,
      [{content,startLine:line,endLine:line}],[wire(axis)],generation);
  };
  put(second,"sea.md","markdown",2,4);
  put(first,"sea.md","markdown",2);
  put(first,"land.go","go",1);
  const engine = new Knowledge(config(path,{ollamaEndpoint:peer.endpoint}));
  t.after(() => engine.close());
  const signal = new AbortController().signal;
  const rank = (filters = {}, repositories = [second,first]) =>
    engine.call("index.rank",{repositories,query:"whale",filters},signal);
  const result = await rank();
  assert.equal(peer.received.length,1);
  assert.deepEqual(peer.received[0].input,["search_query: whale"]);
  assert.deepEqual(result.candidates.map((c) => [c.repositoryId,c.path,c.score,c.startLine,c.endLine]),
    [[first,"sea.md",1,1,1],[second,"sea.md",1,4,4],[first,"land.go",0,1,1]]);
  assert.equal(result.candidateCeilingReached,false);
  assert.equal((await rank({path:"sea.md",language:"markdown",documentId:hash("sea.md")},[second])).candidates.length,1);
  assert.deepEqual((await rank({language:"markdown",path:"land.go"})).candidates,[]);
  await assert.rejects(() => rank({path:"../sea.md"}),isInvalidParams);
  await assert.rejects(() => rank({},[second,second]),isInvalidParams);

  const {repositoryId,chunkId,fingerprint} = result.candidates[0];
  const key = {repositoryId,chunkId,fingerprint};
  const request = (keys) => engine.call("index.bodies",{keys},signal);
  assert.deepEqual((await request([key])).bodies,[{content:"sea.md\n",contentHash:hash("sea.md\n")}]);
  store.removeFile(first,active,hash("sea.md"),fingerprint,generation,() => {});
  assert.deepEqual((await request([key])).bodies,[null]);
  for (let n=0; n<28; n++) put(first,"file"+n+".md","markdown",2);
  const capped = await rank();
  assert.equal(capped.candidates.length,24);
  assert.equal(capped.candidateCeilingReached,true);
  peer.rotate();
  assert.deepEqual((await rank()).candidates,[]);
  store.close();
  engine.close();
});

test("indexed retrieval skips the provider when repository or metadata filters match no chunks", async (t) => {
  const path = temporary(t);
  const peer = await fixture(t);
  peer.mode("runner unavailable");
  const store = new Storage(path);
  const engine = new Knowledge(config(path,{ollamaEndpoint:peer.endpoint}));
  const active = profile("ollama","nomic-embed-text:latest","a".repeat(64),1);
  const generation = "A".repeat(26);
  const repository = hash("checkout"), emptyRepository = hash("empty checkout");
  const document = hash("sea.md"), content = "A whale swims.\n";
  const signal = new AbortController().signal;
  const rank = (repositories = [repository], filters = {}) =>
    engine.call("index.rank",{repositories,query:"whale",filters},signal);
  const empty = {candidates: [], candidateCeilingReached: false};
  try {
    assert.deepEqual(await rank(),empty);
    assert.equal(existsSync(join(path,"radar.sqlite")),false);
    store.ensureIndex(repository,active,generation);
    store.ensureIndex(emptyRepository,active,generation);
    assert.deepEqual(await rank(),empty);
    assert.deepEqual(peer.requests,[]);

    store.replaceFile(repository,active,document,"",hash(content),"sea.md","markdown",
      [{content,startLine:1,endLine:1}],[wire(2)],generation);
    assert.deepEqual(await rank([emptyRepository]),empty);
    assert.deepEqual(await rank([repository],{path:"other.md"}),empty);
    assert.deepEqual(await rank([repository],{language:"go"}),empty);
    assert.deepEqual(await rank([repository],{documentId:hash("other.md")}),empty);
    assert.deepEqual(peer.requests,[]);

    await assert.rejects(() => rank([repository],{path:"sea.md",language:"markdown",documentId:document}),code(-32112));
    assert.deepEqual(peer.requests,["/api/tags","/api/embed"]);
  } finally {
    engine.close();
    store.close();
  }
});

function temporary(t) {
  const path = mkdtempSync(join(tmpdir(), "boba-radar-"));
  t.after(() => rmSync(path, { recursive: true, force: true }));
  return path;
}

async function fixture(t) {
  let digest = "a".repeat(64);
  let mode = "valid";
  const received = [];
  const requests = [];
  const server = createServer(async (req, res) => {
    requests.push(req.url);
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
        if (mode === "runner unavailable") { res.writeHead(503).end(); return; }
        res.end(JSON.stringify({ model:body.model, embeddings:body.input.map((item) =>
          mode === "broken" ? [1,2] : vector(item.includes("whale") ? 2 : 1)) }));
      } catch { res.destroy(); }
    } else { res.writeHead(404).end(); }
  }).listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => { server.closeAllConnections(); server.close(); });
  return {
    endpoint:"http://127.0.0.1:"+server.address().port, received, requests,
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
