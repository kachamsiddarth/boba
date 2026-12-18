import { isAbsolute } from "node:path";
import { KnowledgeError, Ollama, Transformers } from "./embeddings.js";
import type { Profile, Provider } from "./embeddings.js";
import { fields, object } from "./protocol.js";
import { Storage } from "./storage.js";
import type { Chunk, ChunkInfo, Filter } from "./storage.js";
export { KnowledgeError };

export const knowledgeMethods = ["knowledge.capabilities","embedding.profile","embedding.health",
  "embedding.documents","embedding.query","storage.health","storage.ensure","storage.put","storage.get",
  "storage.search","storage.deleteDocument"] as const;
export type KnowledgeMethod = typeof knowledgeMethods[number];
export type KnowledgeResult = { providers: string[]; active: string; dimensions: number; maxBatch: number } |
  { profile: Profile; vectors?: string[] } | { status: "ok" } | { chunk: ChunkInfo } |
  { matches: { chunk: ChunkInfo; score: number }[] } | { deleted: number };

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

  close(): void { this.storage.close(); }

  async call(method: KnowledgeMethod, params: unknown, signal: AbortSignal): Promise<KnowledgeResult> {
    validate(object(params));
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
        store(() => this.storage.checkProfile(name,active));
        const embedded = await this.engine.embed([query],true,signal,active);
        signal.throwIfAborted();
        return store(() => this.storage.search(name,embedded.profile,embedded.vectors[0],selection,limit));
      }
      case "storage.deleteDocument": {
        const key = params.documentId;
        validate(fields(params,"collection","documentId") && id(key));
        return store(() => this.storage.delete(name,key));
      }
    }
  }
}
