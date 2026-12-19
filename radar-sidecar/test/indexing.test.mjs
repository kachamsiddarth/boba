import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { test } from "node:test";
import { splitSource, hash } from "../dist/chunks.js";
import { profile } from "../dist/embeddings.js";
import { Storage } from "../dist/storage.js";

test("Markdown preserves heading ranges and ignores headings in fenced code", () => {
  const source = "# One\nbody\n```\n# code\n```\n## Two\nother\n";
  const first = splitSource(source,"markdown",[]);
  assert.deepEqual(first,splitSource(source,"markdown",[]));
  assert.deepEqual(first.map(({startLine,endLine})=>[startLine,endLine]),[[1,5],[6,7]]);
  const long = "🙂".repeat(300);
  const fallback = splitSource(long,"text",[]);
  assert.equal(fallback.map((part)=>part.content).join(""),long);
  assert.ok(fallback.every((part)=> Buffer.byteLength(part.content)<=448 && part.startLine===1 && part.endLine===1));
});

test("file replacement checks the previous fingerprint and rolls back atomically", () => {
  const path = mkdtempSync(join(tmpdir(),"boba-index-"));
  const db = new Storage(path);
  const active = profile("ollama","model","a".repeat(64),1);
  const repo = hash("repo"), doc = hash("source.md");
  const generation = "A".repeat(26);
  const first = hash("first"), second = hash("second");
  const blob = Buffer.alloc(3072);
  blob.writeFloatLE(1);
  const vector = blob.toString("base64");
  const spans = [{content:"before",startLine:1,endLine:2}];
  try {
    db.ensureIndex(repo,active,generation);
    db.replaceFile(repo,active,doc,"",first,"source.md","markdown",spans,[vector],generation);
    assert.throws(() => db.replaceFile(repo,active,doc,"",second,"source.md","markdown",spans,[vector],generation),{code:-32113});
    assert.throws(() => db.replaceFile(repo,active,doc,first,second,"source.md","markdown",
      [{content:"bad",startLine:null,endLine:2}],[vector],generation));
    assert.equal(db.inventory(repo,active,"").files[0].fingerprint,first);
    assert.equal(db.fileSpans(repo,active,doc).spans[0].endLine,2);
    db.close();
    assert.equal(db.inventory(repo,active,"").files[0].fingerprint,first);
    const other = new Storage(path);
    const newer = "B".repeat(26);
    try { other.ensureIndex(repo,active,newer); }
    finally { other.close(); }
    assert.throws(() => db.removeFile(repo,active,doc,first,generation,() => {}),{code:-32113});
    assert.throws(() => db.replaceFile(repo,active,doc,first,second,"source.md","markdown",spans,[vector],generation),{code:-32113});
    let checks = 0;
    assert.throws(() => db.removeFile(repo,active,doc,first,newer,() => {
      if (++checks === 2) throw new Error("filesystem changed");
    }),/filesystem changed/);
    assert.equal(db.fileSpans(repo,active,doc).spans.length,1);
    assert.equal(db.removeFile(repo,active,doc,first,newer,() => {}).chunks,1);
    assert.deepEqual(db.inventory(repo,active,"").files,[]);
  } finally { db.close(); rmSync(path,{recursive:true,force:true}); }
});

test("upgrading a version-one database preserves its Phase 2 vectors", () => {
  const path = mkdtempSync(join(tmpdir(), "boba-index-migration-"));
  const store = new Storage(path);
  const active = profile("ollama", "model", "a".repeat(64));
  const blob = Buffer.alloc(3072);
  blob.writeFloatLE(1);
  const vector = blob.toString("base64");
  try {
    store.ensure("manual", active);
    store.put("manual", active, {
      id: "original", documentId: "doc", repositoryId: "repo", sourcePath: "note.md",
      index: 0, content: "Phase 2 text", label: "fixture",
    }, vector);
    store.close();
    const legacy = new DatabaseSync(join(path, "radar.sqlite"));
    try {
      legacy.exec(`
        DROP TABLE indexed_files;
        DROP TABLE indexed_repositories;
        ALTER TABLE chunks DROP COLUMN start_line;
        ALTER TABLE chunks DROP COLUMN end_line;
        PRAGMA user_version=1;
      `);
    } finally {
      legacy.close();
    }
    assert.equal(store.get("manual", "original").chunk.id, "original");
    store.ensureIndex(hash("checkout"), profile("ollama", "model", "a".repeat(64), 1), "A".repeat(26));
    assert.deepEqual(store.search("manual", active, vector, {}, 1).matches.map(({chunk, score}) => [chunk.id, score]),
      [["original", 1]]);
  } finally {
    store.close();
    rmSync(path, { recursive: true, force: true });
  }
});

test("Radar pins and dismissals persist without changing indexed content", () => {
  const path = mkdtempSync(join(tmpdir(),"boba-radar-prefs-"));
  const profileForIndex = profile("ollama","model","a".repeat(64),1);
  const repo = hash("checkout"), doc = hash("source.md"), chunkId = hash(doc+":0");
  const generation = "A".repeat(26), content = "hello\n", fingerprint = hash(content);
  const ref = {repositoryId:repo,chunkId,fingerprint,path:"source.md",language:"markdown",startLine:1,endLine:1,score:0.8};
  const blob = Buffer.alloc(3072);
  blob.writeFloatLE(1);
  const vector = blob.toString("base64");
  const first = new Storage(path), second = new Storage(path), third = new Storage(path);
  try {
    first.ensureIndex(repo,profileForIndex,generation);
    first.replaceFile(repo,profileForIndex,doc,"",fingerprint,ref.path,ref.language,
      [{content,startLine:1,endLine:1}],[vector],generation);
    first.setPreference("pin",ref);
    first.setPreference("pin",ref);
    first.close();
    assert.deepEqual(second.pins([repo],0),{references:[ref],more:false});
    assert.deepEqual(second.repositoryStats([repo]).repositories.map(({repositoryId,files}) => [repositoryId,files]),[[repo,1]]);
    second.setPreference("unpin",ref);
    second.close();
    assert.deepEqual(third.pins([repo],0).references,[]);
    assert.equal(third.indexedCandidates([repo],profileForIndex,vector,{omitDismissed:true}).candidates.length,1);
    third.setPreference("dismiss",ref);
    third.close();
    assert.equal(first.hasIndexedCandidates([repo],{omitDismissed:true}),false);
    assert.equal(first.indexedCandidates([repo],profileForIndex,vector,{omitDismissed:true}).candidates.length,0);
    assert.equal(first.indexedCandidates([repo],profileForIndex,vector,{}).candidates.length,1);
    assert.equal(first.indexedBodies([ref]).bodies[0].content,content);
  } finally {
    first.close(); second.close(); third.close();
    rmSync(path,{recursive:true,force:true});
  }
});
