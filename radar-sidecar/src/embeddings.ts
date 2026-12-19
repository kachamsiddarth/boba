import { Embeddings } from "@langchain/core/embeddings";
import { createHash } from "node:crypto";
import { createReadStream } from "node:fs";
import { lstat, realpath } from "node:fs/promises";
import { isAbsolute, join } from "node:path";
import { object } from "./protocol.js";
import { modelAssets } from "./model-assets.js";

export const modelRevision = "e9b6763023c676ca8431644204f50c2b100d9aab";
export const dimensions = 768;
export const model = "nomic-embed-text:latest";
const documentPrefix = "search_document:";
const queryPrefix = "search_query:";

export const messages = {
  [-32002]: "Knowledge engine busy",
  [-32100]: "Knowledge engine unavailable",
  [-32101]: "Local Ollama unavailable",
  [-32102]: "Ollama model missing. Run ollama pull nomic-embed-text explicitly",
  [-32103]: "Invalid embedding provider response",
  [-32104]: "Local model assets unavailable or failed integrity or loading checks",
  [-32105]: "Embedding profile mismatch. Use another collection or reindex",
  [-32106]: "Radar storage unavailable or corrupt",
  [-32107]: "Collection or chunk not found",
  [-32108]: "Chunk ID already exists",
  [-32109]: "Radar storage capacity reached",
  [-32110]: "Embedding request deadline exceeded",
  [-32111]: "Embedding input exceeds provider limits",
  [-32112]: "Ollama could not run the model. Check the local Ollama server and runner installation",
  [-32113]: "Indexed file changed in another session. Rescan before writing",
} as const;
export class KnowledgeError extends Error {
  constructor(readonly code: keyof typeof messages) { super(messages[code]); }
}

export interface Profile {
  id: string; provider: "ollama" | "transformers"; model: string; revision: string;
  dimensions: number; normalization: "l2-float32";
  documentPrefix: string; queryPrefix: string; chunkerVersion: number; schemaVersion: 1;
}

export function profile(provider: Profile["provider"], model: string, revision: string, chunkerVersion = 0): Profile {
  if (!/^(?:[a-f0-9]{40}|[a-f0-9]{64})$/.test(revision)) throw new KnowledgeError(-32103);
  const fields = { provider, model, revision, dimensions, normalization: "l2-float32", documentPrefix,
    queryPrefix, chunkerVersion, schemaVersion: 1 } as const;
  return { id: createHash("sha256").update(JSON.stringify(fields)).digest("hex"), ...fields };
}

export interface Provider {
  inspect(signal: AbortSignal): Promise<Profile>;
  embed(texts: string[], query: boolean, signal: AbortSignal, expected?: Profile): Promise<{ profile: Profile; vectors: string[] }>;
}

export function prefix(text: string, query: boolean): string {
  const expected = query ? queryPrefix : documentPrefix;
  const other = query ? documentPrefix : queryPrefix;
  const input = text.trim();
  const content = input.startsWith(expected) ? input.slice(expected.length).trimStart() : input;
  if (!content || content.startsWith(other) || content.startsWith(expected)) {
    throw new KnowledgeError(-32111);
  }
  return expected + " " + content;
}

function wireVector(value: number[]): string {
  if (value.length !== dimensions || !value.every(Number.isFinite)) throw new KnowledgeError(-32103);
  const norm = Math.hypot(...value);
  if (!Number.isFinite(norm) || norm === 0) throw new KnowledgeError(-32103);
  const buffer = Buffer.alloc(dimensions * 4);
  value.forEach((item, i) => buffer.writeFloatLE(item / norm, i * 4));
  return buffer.toString("base64");
}

export function parseVector(value: unknown): Buffer {
  if (typeof value !== "string" || value.length !== dimensions * 4 * 4 / 3) throw new KnowledgeError(-32103);
  const bytes = Buffer.from(value, "base64");
  if (bytes.length !== dimensions * 4 || bytes.toString("base64") !== value) throw new KnowledgeError(-32103);
  let norm = 0;
  for (let i = 0; i < bytes.length; i += 4) norm += bytes.readFloatLE(i) ** 2;
  if (!Number.isFinite(norm) || Math.abs(norm - 1) > 0.0001) throw new KnowledgeError(-32103);
  return bytes;
}

// Adapt provider inference to LangChain's document/query embeddings interface.
// Sidecar request ownership and cancellation remain in our own provider layer.
class LocalEmbeddings extends Embeddings {
  constructor(private readonly run: (texts: string[]) => Promise<number[][]>) { super({ maxRetries: 0 }); }
  embedDocuments(texts: string[]): Promise<number[][]> { return this.run(texts.map((text) => prefix(text, false))); }
  async embedQuery(text: string): Promise<number[]> { return (await this.run([prefix(text, true)]))[0]; }
}

async function calculate(active: Profile, texts: string[], query: boolean, signal: AbortSignal,
  run: (texts: string[]) => Promise<number[][]>) {
  signal.throwIfAborted();
  const engine = new LocalEmbeddings(async (batch) => {
    const values = await run(batch);
    if (values.length !== batch.length || !values.every(Array.isArray)) throw new KnowledgeError(-32103);
    return values;
  });
  const vectors = query ? [await engine.embedQuery(texts[0])] : await engine.embedDocuments(texts);
  signal.throwIfAborted();
  return { profile: active, vectors: vectors.map(wireVector) };
}

export class Ollama implements Provider {
  constructor(private readonly endpoint: string) {
    if (!/^http:\/\/127\.0\.0\.1(?::[1-9][0-9]{0,4})?$/.test(endpoint) || Number(new URL(endpoint).port)>65535) {
      throw new KnowledgeError(-32101);
    }
  }

  private async request(path: "/api/tags" | "/api/embed", signal: AbortSignal, texts?: string[]): Promise<unknown> {
    const deadline = AbortSignal.timeout(20_000);
    try {
      const response = await fetch(this.endpoint + path, {
        redirect: "error", signal: AbortSignal.any([signal, deadline]),
        ...(texts ? { method: "POST", headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ model, input: texts, truncate: false }) } : {}),
      });
      if (!response.ok || !response.body) {
        await response.body?.cancel();
        throw new KnowledgeError(response.status >= 500 ? -32112 :
          response.status === 404 && texts ? -32102 : response.status === 400 && texts ? -32111 : -32103);
      }
      const reader = response.body.getReader();
      const parts: Uint8Array[] = [];
      let size = 0;
      try {
        for (;;) {
          const part = await reader.read();
          if (part.done) break;
          size += part.value.length;
          if (size > 128 * 1024) throw new KnowledgeError(-32103);
          parts.push(part.value);
        }
      } finally { await reader.cancel().catch(() => {}); }
      try { return JSON.parse(Buffer.concat(parts, size).toString("utf8")); }
      catch { throw new KnowledgeError(-32103); }
    } catch (err) {
      signal.throwIfAborted();
      if (deadline.aborted) throw new KnowledgeError(-32110);
      throw err instanceof KnowledgeError ? err : new KnowledgeError(-32101);
    }
  }

  async inspect(signal: AbortSignal): Promise<Profile> {
    const result = await this.request("/api/tags", signal);
    if (!object(result) || !Array.isArray(result.models)) throw new KnowledgeError(-32103);
    const entry: unknown = result.models.find((item: unknown) => object(item) && item.name === model);
    if (!object(entry)) throw new KnowledgeError(-32102);
    if (typeof entry.digest !== "string" || !/^[0-9a-f]{64}$/.test(entry.digest) || !object(entry.details) || entry.details.format !== "gguf" ||
        entry.remote_host || entry.remote_model) {
      throw new KnowledgeError(-32103);
    }
    return profile("ollama", model, entry.digest);
  }

  async embed(texts: string[], query: boolean, signal: AbortSignal, expected?: Profile) {
    const active = await this.inspect(signal);
    if (expected && expected.id !== active.id) throw new KnowledgeError(-32105);
    const result = await calculate(active, texts, query, signal, async (batch) => {
      const response = await this.request("/api/embed", signal, batch);
      if (!object(response) || response.model !== model || !Array.isArray(response.embeddings)) throw new KnowledgeError(-32103);
      return response.embeddings;
    });
    if ((await this.inspect(signal)).id !== active.id) throw new KnowledgeError(-32105);
    return result;
  }
}

type Extractor = { 
  (texts: string[], options: { pooling: "mean"; normalize: boolean }): Promise<{ tolist(): unknown }>;
  tokenizer: { encode(text: string): number[] };
};

export class Transformers implements Provider {
  private loaded?: Promise<Extractor>;
  private readonly active = profile("transformers", "nomic-ai/nomic-embed-text-v1.5:int8", modelRevision);
  constructor(private readonly directory: string) {}

  private async load(): Promise<Extractor> {
    try {
      if (!isAbsolute(this.directory)) throw new Error();
      const root = await realpath(this.directory);
      for (const [file, digest] of Object.entries(modelAssets)) {
        const target = join(root, file);
        const info = await lstat(target);
        if (!info.isFile() || info.size > 150_000_000 || await realpath(target) !== target) throw new Error();
        const hash = createHash("sha256");
        for await (const bytes of createReadStream(target)) hash.update(bytes);
        if (hash.digest("hex") !== digest) throw new Error();
      }
      const { env, pipeline } = await import("@huggingface/transformers");
      env.allowRemoteModels = false;
      env.useFSCache = false;
      return await pipeline("feature-extraction", root, { device: "cpu", dtype: "q8", local_files_only: true }) as unknown as Extractor;
    } catch { throw new KnowledgeError(-32104); }
  }

  async inspect(signal: AbortSignal): Promise<Profile> {
    signal.throwIfAborted();
    await (this.loaded ??= this.load());
    signal.throwIfAborted();
    return this.active;
  }

  async embed(texts: string[], query: boolean, signal: AbortSignal, expected?: Profile) {
    if (expected && expected.id !== this.active.id) throw new KnowledgeError(-32105);
    await this.inspect(signal);
    const extractor = await this.loaded!;
    return calculate(this.active, texts, query, signal, async (batch) => {
      if (batch.some((text) => extractor.tokenizer.encode(text).length > 512)) throw new KnowledgeError(-32111);
      const output = (await extractor(batch, { pooling: "mean", normalize: false })).tolist();
      if (!Array.isArray(output)) throw new KnowledgeError(-32103);
      return output;
    });
  }
}
