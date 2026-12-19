import { lstatSync, realpathSync } from "node:fs";
import { isAbsolute, join, parse, resolve } from "node:path";
import { KnowledgeError, Ollama, Transformers, profile } from "./embeddings.js";
import type { Profile, Provider } from "./embeddings.js";
import { chunkerVersion, hash, maxFileBytes, splitSource } from "./chunks.js";
import { fields, object } from "./protocol.js";
import { Storage } from "./storage.js";
import type { Candidate, CandidateKey, Chunk, ChunkInfo, Filter } from "./storage.js";
export { KnowledgeError };

export const knowledgeMethods = ["knowledge.capabilities","embedding.profile","embedding.health",
  "embedding.documents","embedding.query","storage.health","storage.ensure","storage.put","storage.get",
  "storage.search","storage.deleteDocument","index.ensure","index.inventory","index.remove","index.spans",
  "index.rank","index.bodies","index.preference","index.pins","index.repos",
  "index.start","index.status","index.cancel"] as const;
export type KnowledgeMethod = typeof knowledgeMethods[number];
export type KnowledgeResult = { providers: string[]; active: string; dimensions: number; maxBatch: number } |
  { profile: Profile; vectors?: string[] } | { status: "ok" } | { chunk: ChunkInfo } |
  { matches: { chunk: ChunkInfo; score: number }[] } | { deleted: number } |
  { files: Record<string, unknown>[] } | { chunks: number } |
  { repositoryId: string; sourcePath: string; language: string; spans: Record<string, unknown>[] } |
  { candidates: Candidate[]; candidateCeilingReached: boolean } |
  { references: Candidate[]; more: boolean } |
  { repositories: Record<string, unknown>[] } |
  { bodies: ({content: string; contentHash: string} | null)[] } | IndexStatus;

type IndexStatus = {
  state: "missing" | "running" | "complete" | "failed" | "canceled";
  done: number;
  total: number;
  code?: number;
};
type IndexJob = { id: string; abort: AbortController; status: IndexStatus };

class InvalidParams extends Error {}
export function isInvalidParams(err: unknown): boolean { return err instanceof InvalidParams; }
function validate(condition: unknown): asserts condition {
  if (!condition) throw new InvalidParams();
}
function id(value: unknown, empty = false): value is string {
  return typeof value === "string" && (empty && value === "" || /^[a-zA-Z0-9_-]{1,64}$/.test(value));
}
function text(value: unknown): value is string {
  return typeof value === "string" && value.trim().length > 0 && Buffer.byteLength(value) <= 3000 && !value.includes("\0");
}
function label(value: unknown): value is string {
  return typeof value === "string" && /^[a-zA-Z0-9 _.-]{0,64}$/.test(value);
}
function source(value: unknown): value is string {
  return typeof value === "string" && (value === "" || value.length <= 240 &&
    value.split("/").every((part) => /^[a-zA-Z0-9_. -]+$/.test(part) && part !== "." && part !== ".."));
}
function digest(value: unknown, empty = false): value is string {
  return typeof value === "string" && (empty && value === "" || /^[a-f0-9]{64}$/.test(value));
}
function repositoryIDs(value: unknown): value is string[] {
  return Array.isArray(value) && value.length > 0 && value.length <= 32 &&
    value.every((item) => digest(item)) && new Set(value).size === value.length;
}
function reference(value: unknown): value is Candidate {
  return object(value) && fields(value,"repositoryId","chunkId","fingerprint","path","language","startLine","endLine","score") &&
    digest(value.repositoryId) && digest(value.chunkId) && digest(value.fingerprint) && sourcePath(value.path) &&
    (value.language === "go" || value.language === "markdown" || value.language === "text") &&
    typeof value.startLine === "number" && Number.isSafeInteger(value.startLine) && value.startLine > 0 &&
    typeof value.endLine === "number" && Number.isSafeInteger(value.endLine) && value.endLine >= value.startLine &&
    typeof value.score === "number" && value.score >= -1 && value.score <= 1;
}
function sourcePath(value: unknown, maxBytes = 240): value is string {
  return typeof value === "string" && Buffer.byteLength(value) <= maxBytes &&
    value.split("/").every((part) => part && part !== "." && part !== ".." && !/[\\:<>|"*?\x00-\x1f]/.test(part));
}
function indexedProfile(base: Profile): Profile {
  return profile(base.provider,base.model,base.revision,chunkerVersion);
}

function generationID(value: unknown): value is string {
  return typeof value === "string" && /^[A-Z2-7]{26}$/.test(value);
}

function pruneCheck(repo: string, root: unknown, observations: unknown, signal: AbortSignal): () => void {
  validate(typeof root === "string" && isAbsolute(root) && root === resolve(root) && root !== parse(root).root &&
    (process.platform !== "win32" || /^[A-Za-z]:\\/.test(root)) &&
    hash(process.platform === "win32" ? root.replaceAll("\\","/") : root) === repo &&
    Array.isArray(observations) && observations.length >= 2 && observations.length <= 110);
  const entries = observations.map((entry: unknown) => {
    validate(object(entry) && fields(entry,"path","stamp") && (entry.path === "." || sourcePath(entry.path, 256)));
    const {path, stamp} = entry;
    validate(stamp === null || object(stamp) && fields(stamp,"mode","modifiedMillis","size") &&
      (stamp.mode === "file" || stamp.mode === "directory" || stamp.mode === "link") &&
      Number.isSafeInteger(stamp.modifiedMillis) && Number.isSafeInteger(stamp.size));
    return {path,stamp};
  });
  validate(entries[0].path === "." && entries[0].stamp?.mode === "directory");
  return () => {
    signal.throwIfAborted();
    if (realpathSync(root) !== root) throw new KnowledgeError(-32113);
    for (const {path,stamp} of entries) {
      const info = lstatSync(join(root,path), { bigint: true, throwIfNoEntry: false });
      if (!stamp && !info) continue;
      if (!stamp || !info ||
        (info.isDirectory() ? "directory" : info.isSymbolicLink() ? "link" : info.isFile() ? "file" : "") !== stamp.mode ||
        Number(info.mtimeNs / 1_000_000n) !== stamp.modifiedMillis ||
        stamp.mode === "file" && Number(info.size) !== stamp.size) throw new KnowledgeError(-32113);
    }
  };
}

function chunk(value: unknown): Chunk {
  validate(object(value) && fields(value,"id","documentId","repositoryId","sourcePath","index","content","label") &&
    id(value.id) && id(value.documentId) && id(value.repositoryId,true) && source(value.sourcePath) &&
    typeof value.index === "number" && Number.isSafeInteger(value.index) && value.index >= 0 &&
    text(value.content) && label(value.label));
  return { id:value.id, documentId:value.documentId, repositoryId:value.repositoryId, sourcePath:value.sourcePath,
    index:value.index, content:value.content, label:value.label };
}

function filter(value: unknown): Filter {
  validate(object(value) && Object.keys(value).every((key) => ["documentId","repositoryId","label"].includes(key)) &&
    (value.documentId === undefined || id(value.documentId)) && (value.repositoryId === undefined || id(value.repositoryId,true)) &&
    (value.label === undefined || label(value.label)));
  return { documentId:value.documentId, repositoryId:value.repositoryId, label:value.label };
}

function store<T>(operation: () => T): T {
  try { return operation(); } catch (err) { throw err instanceof KnowledgeError ? err : new KnowledgeError(-32106); }
}

export class Knowledge {
  private readonly storage: Storage;
  private readonly engine: Provider;
  private readonly active: string;
  private indexJob?: IndexJob;
  constructor(config: unknown) {
    validate(object(config) && fields(config,"provider","dataDir","modelDir","ollamaEndpoint") &&
      typeof config.dataDir === "string" && isAbsolute(config.dataDir) &&
      typeof config.modelDir === "string" && typeof config.ollamaEndpoint === "string");
    if (config.provider === "ollama") this.engine = new Ollama(config.ollamaEndpoint || "http://127.0.0.1:11434");
    else if (config.provider === "transformers") {
      validate(isAbsolute(config.modelDir));
      this.engine = new Transformers(config.modelDir);
    } else throw new InvalidParams();
    this.active = config.provider;
    this.storage = new Storage(config.dataDir);
  }

  close(): void {
    this.indexJob?.abort.abort();
    this.storage.close();
  }

  private indexControl(method: string, params: Record<string, unknown>): IndexStatus {
    const { operation, ...file } = params;
    validate(generationID(operation));
    const current = this.indexJob;
    if (method !== "index.start") {
      validate(fields(params,"operation"));
      if (current?.id !== operation) return {state:"missing",done:0,total:0};
      if (method === "index.cancel" && current.status.state === "running") current.abort.abort();
      return current.status;
    }
    if (current?.id === operation) return current.status;
    if (current?.status.state === "running") throw new KnowledgeError(-32002);
    const repo = file.collection;
    validate(digest(repo));
    const job: IndexJob = {id:operation, abort:new AbortController(), status:{state:"running",done:0,total:0}};
    this.indexJob = job;
    // Return the operation ID's status before starting provider work.
    setImmediate(() => {
      const report = (done: number, total: number) => { job.status = {state:"running",done,total}; };
      void this.index("index.replace",repo,file,job.abort.signal,report).then(() => {
        job.status = {...job.status,state:"complete"};
      }).catch((err: unknown) => {
        job.status = job.abort.signal.aborted
          ? {...job.status,state:"canceled"}
          : {...job.status,state:"failed",code:isInvalidParams(err) ? -32602 : err instanceof KnowledgeError ? err.code : -32603};
      });
    });
    return job.status;
  }

  async call(method: KnowledgeMethod, params: unknown, signal: AbortSignal): Promise<KnowledgeResult> {
    validate(object(params));
    if (method === "index.start" || method === "index.status" || method === "index.cancel") {
      return this.indexControl(method,params);
    }
    if (this.indexJob?.status.state === "running") throw new KnowledgeError(-32002);
    switch (method) {
      case "knowledge.capabilities":
        validate(fields(params));
        return { providers:["ollama","transformers"], active:this.active, dimensions:768, maxBatch:2 };
      case "embedding.profile":
        validate(fields(params));
        return { profile:await this.engine.inspect(signal) };
      case "embedding.health":
        validate(fields(params));
        return { profile:(await this.engine.embed(["readiness check"],true,signal)).profile };
      case "embedding.documents": {
        const inputs: unknown = params.texts;
        validate(fields(params,"texts") && Array.isArray(inputs) && inputs.length>=1 && inputs.length<=2 && inputs.every(text));
        return this.engine.embed(inputs,false,signal);
      }
      case "embedding.query": {
        const query = params.text;
        validate(fields(params,"text") && text(query));
        return this.engine.embed([query],true,signal);
      }
      case "storage.health":
        validate(fields(params));
        return store(() => this.storage.health());
      case "index.rank": {
        const { repositories, query, filters } = params;
        validate(fields(params,"repositories","query","filters") && text(query) && repositoryIDs(repositories) &&
          object(filters) && Object.keys(filters).every((key) => ["path","language","documentId","omitDismissed"].includes(key)));
        const {path, language, documentId, omitDismissed} = filters;
        validate((path === undefined || sourcePath(path)) &&
          (language === undefined || language === "go" || language === "markdown" || language === "text") &&
          (documentId === undefined || digest(documentId)) && (omitDismissed === undefined || typeof omitDismissed === "boolean"));
        signal.throwIfAborted();
        const selection = {path,language,documentId,omitDismissed};
        if (!store(() => this.storage.hasIndexedCandidates(repositories,selection))) {
          return {candidates: [], candidateCeilingReached: false};
        }
        const embedded = await this.engine.embed([query],true,signal);
        signal.throwIfAborted();
        return store(() => this.storage.indexedCandidates(repositories,indexedProfile(embedded.profile),
          embedded.vectors[0], selection));
      }
      case "index.bodies": {
        const {keys} = params;
        validate(fields(params,"keys") && Array.isArray(keys) && keys.length > 0 && keys.length <= 6 &&
          keys.every((key) => object(key) && fields(key,"repositoryId","chunkId","fingerprint") &&
            digest(key.repositoryId) && digest(key.chunkId) && digest(key.fingerprint)));
        signal.throwIfAborted();
        return store(() => this.storage.indexedBodies(keys as CandidateKey[]));
      }
      case "index.preference": {
        const {action, candidate} = params;
        validate(fields(params,"action","candidate") && (action === "pin" || action === "unpin" || action === "dismiss") && reference(candidate));
        signal.throwIfAborted();
        return store(() => this.storage.setPreference(action,candidate));
      }
      case "index.pins": {
        const {repositories, offset} = params;
        validate(fields(params,"repositories","offset") && repositoryIDs(repositories) && typeof offset === "number" &&
          Number.isSafeInteger(offset) && offset >= 0 && offset < 1024);
        signal.throwIfAborted();
        return store(() => this.storage.pins(repositories,offset));
      }
      case "index.repos": {
        const {repositories} = params;
        validate(fields(params,"repositories") && repositoryIDs(repositories));
        signal.throwIfAborted();
        return store(() => this.storage.repositoryStats(repositories));
      }
    }
    const name = params.collection;
    validate(id(name));
    switch (method) {
      case "storage.ensure": {
        validate(fields(params,"collection"));
        const active = await this.engine.inspect(signal);
        signal.throwIfAborted();
        return store(() => this.storage.ensure(name,active));
      }
      case "storage.put": {
        validate(fields(params,"collection","chunk"));
        const item = chunk(params.chunk);
        const active = await this.engine.inspect(signal);
        store(() => this.storage.checkProfile(name,active));
        const embedded = await this.engine.embed([item.content],false,signal,active);
        signal.throwIfAborted();
        return store(() => this.storage.put(name,embedded.profile,item,embedded.vectors[0]));
      }
      case "storage.get": {
        const key = params.id;
        validate(fields(params,"collection","id") && id(key));
        return store(() => this.storage.get(name,key));
      }
      case "storage.search": {
        const query = params.text, limit = params.limit;
        validate(fields(params,"collection","text","limit","filter") && text(query) &&
          typeof limit === "number" && Number.isInteger(limit) && limit >= 1 && limit <= 5);
        const selection = filter(params.filter);
        const active = await this.engine.inspect(signal);
        const target = store(() => this.storage.isIndexed(name)) ? indexedProfile(active) : active;
        store(() => this.storage.checkProfile(name,target));
        const embedded = await this.engine.embed([query],true,signal,active);
        signal.throwIfAborted();
        return store(() => this.storage.search(name,target,embedded.vectors[0],selection,limit));
      }
      case "storage.deleteDocument": {
        const key = params.documentId;
        validate(fields(params,"collection","documentId") && id(key));
        return store(() => this.storage.delete(name,key));
      }
      case "index.ensure":
      case "index.inventory":
      case "index.remove":
      case "index.spans":
        validate(digest(name));
        return this.index(method,name,params,signal);
    }
  }

  private async index(method: `index.${string}`, repo: string, params: Record<string, unknown>, signal: AbortSignal,
    report?: (done: number, total: number) => void): Promise<KnowledgeResult> {
    signal.throwIfAborted();
    const base = await this.engine.inspect(signal);
    const active = indexedProfile(base);
    signal.throwIfAborted();
    if (method === "index.ensure") {
      const generation = params.generation;
      validate(fields(params,"collection","generation") && generationID(generation));
      return store(() => this.storage.ensureIndex(repo,active,generation));
    }
    if (method === "index.inventory") {
      const after = params.after;
      validate(fields(params,"collection","after") && digest(after,true));
      return store(() => this.storage.inventory(repo,active,after));
    }
    const id = params.documentId;
    validate(digest(id));
    if (method === "index.spans") {
      validate(fields(params,"collection","documentId"));
      return store(() => this.storage.fileSpans(repo,active,id));
    }
    const expected = params.expected;
    const generation = params.generation;
    validate(generationID(generation));
    if (method === "index.remove") {
      validate(fields(params,"collection","documentId","expected","generation","root","observations") && digest(expected));
      const check = pruneCheck(repo,params.root,params.observations,signal);
      return store(() => this.storage.removeFile(repo,active,id,expected,generation,check));
    }
    const { content, fingerprint, path, language, boundaries } = params;
    validate(method === "index.replace" &&
      fields(params,"collection","documentId","expected","content","fingerprint","path","language","boundaries","generation") &&
      digest(expected,true) && digest(fingerprint) && sourcePath(path) &&
      (language === "go" || language === "markdown" || language === "text") &&
      typeof content === "string" && content.length <= 4*Math.ceil(maxFileBytes/3) && Array.isArray(boundaries) && boundaries.length <= 128);
    const bytes = Buffer.from(content,"base64");
    validate(bytes.length > 0 && bytes.length <= maxFileBytes && bytes.toString("base64") === content && hash(bytes) === fingerprint &&
      hash(path) === id);
    let decoded: string;
    try { decoded = new TextDecoder("utf-8",{fatal:true,ignoreBOM:true}).decode(bytes); }
    catch { throw new InvalidParams(); }
    const lineCount = decoded.split("\n").length;
    validate(!/[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/.test(decoded) &&
      (language === "go" || boundaries.length === 0) &&
      boundaries.every((line,i) => Number.isSafeInteger(line) && line >= 1 && line <= lineCount && (!i || line > boundaries[i-1])));
    const spans = splitSource(decoded,language,boundaries);
    if (spans.length > 64) throw new KnowledgeError(-32109);
    store(() => this.storage.checkProfile(repo,active));
    const vectors: string[] = [];
    report?.(0,spans.length);
    for (let i=0;i<spans.length;i+=2) {
      signal.throwIfAborted();
      const batch = spans.slice(i,i+2).map((part) => part.content);
      const embedded = await this.engine.embed(batch,false,signal,base);
      vectors.push(...embedded.vectors);
      report?.(vectors.length,spans.length);
    }
    signal.throwIfAborted();
    return store(() => this.storage.replaceFile(repo,active,id,expected,fingerprint,path,language,spans,vectors,generation));
  }
}
