import { Console } from "node:console";
import { fields, isMethod, maxFrame, maxPending, methods, object, validID, version } from "./protocol.js";
import type { Request, Response } from "./protocol.js";
import type { Knowledge, KnowledgeMethod } from "./knowledge.js";

// Install before loading any future optional runtime dependencies.
globalThis.console = new Console({ stdout: process.stderr, stderr: process.stderr });

let knowledge: Knowledge | undefined;
let knowledgeProtocol: typeof import("./knowledge.js") | undefined;
if (process.argv.length > 2) {
  try {
    if (process.argv.length !== 4 || process.argv[2] !== "--knowledge") throw new Error();
    knowledgeProtocol = await import("./knowledge.js");
    knowledge = new knowledgeProtocol.Knowledge(JSON.parse(process.argv[3]));
  } catch {
    process.stderr.write("Radar knowledge configuration invalid\n");
    process.exit(1);
  }
}
let work: { id: string; abort: AbortController } | undefined;

const pending = new Map<string, NodeJS.Timeout>();
const frame = Buffer.allocUnsafe(maxFrame);
const decoder = new TextDecoder("utf-8", { fatal: true });
let size = 0;
let lastID = 0n;
let ready = false;
let stopping = false;
let malformedLogged = false;

function stop(code = 0): void {
  if (stopping) return;
  stopping = true;
  for (const timer of pending.values()) clearTimeout(timer);
  pending.clear();
  work?.abort.abort();
  try { knowledge?.close(); } catch { code = 1; }
  process.stdin.destroy();
  process.exitCode = code;
}

function write(response: Response): void {
  if (!process.stdout.write(JSON.stringify(response) + "\n")) process.stdin.pause();
}

function failure(id: string | null, code: number, message: string): void {
  write({ jsonrpc: "2.0", protocolVersion: version, id, success: false, error: { code, message } });
}

function dispatch(request: Request): void {
  const reply = (result: Extract<Response, { success: true }>["result"]) =>
    write({ jsonrpc: "2.0", protocolVersion: version, id: request.id, success: true, result });
  if (!ready && request.method !== "system.handshake") {
    failure(request.id, -32000, "Handshake required");
    return;
  }
  switch (request.method) {
    case "system.handshake":
      ready = true;
      reply({ protocolVersion: version, methods: knowledgeProtocol ? [...methods,...knowledgeProtocol.knowledgeMethods] : methods });
      break;
    case "system.health": reply({ status: "ok" }); break;
    case "system.ping": reply({ message: "pong" }); break;
    case "system.shutdown":
      for (const id of pending.keys()) failure(id, -32800, "Request cancelled");
      reply({ stopped: true });
      stop();
      break;
    case "diagnostic.delay":
      if (pending.size >= maxPending) {
        failure(request.id, -32002, "Too many pending requests");
        return;
      }
      pending.set(request.id, setTimeout(() => {
        pending.delete(request.id);
        reply({ elapsed: true });
      }, request.params.milliseconds));
  }
}

function receive(bytes: Uint8Array): void {
  let value: unknown;
  try {
    value = JSON.parse(decoder.decode(bytes));
  } catch {
    if (!malformedLogged) {
      malformedLogged = true;
      process.stderr.write("Radar sidecar rejected malformed input\n");
    }
    failure(null, -32700, "Invalid JSON");
    return;
  }
  if (!object(value) || value.jsonrpc !== "2.0") {
    failure(null, -32600, "Invalid request");
    return;
  }
  if (value.method === "$/cancelRequest") {
    if (value.protocolVersion !== version || !fields(value, "jsonrpc", "protocolVersion", "method", "params") ||
        !object(value.params) || !fields(value.params, "id") || !validID(value.params.id)) return;
    const id = value.params.id;
    if (work?.id === id) work.abort.abort();
    const timer = pending.get(id);
    if (timer) {
      clearTimeout(timer);
      pending.delete(id);
      failure(id, -32800, "Request cancelled");
    }
    return;
  }
  if (!validID(value.id) || BigInt(value.id) <= lastID) {
    failure(null, -32600, "Invalid or non-increasing request ID");
    return;
  }
  const id = value.id;
  lastID = BigInt(id);
  if (value.protocolVersion !== version) {
    failure(id, -32001, "Unsupported protocol version");
    return;
  }
  if (!fields(value, "jsonrpc", "protocolVersion", "id", "method", "params")) {
    failure(id, -32600, "Invalid request");
    return;
  }
  const method = knowledgeProtocol?.knowledgeMethods.find((candidate) => candidate === value.method);
  if (method && knowledge) {
    runKnowledge(knowledge,method,id,value.params);
    return;
  }
  if (!isMethod(value.method)) {
    failure(id, -32601, "Unknown method");
    return;
  }
  const params = value.params;
  if (value.method === "diagnostic.delay") {
    if (!object(params) || !fields(params, "milliseconds") ||
        typeof params.milliseconds !== "number" || !Number.isInteger(params.milliseconds) ||
        params.milliseconds < 0 || params.milliseconds > 5000) {
      failure(id, -32602, "Invalid parameters");
      return;
    }
    dispatch({ jsonrpc: "2.0", protocolVersion: version, id, method: value.method, params: { milliseconds: params.milliseconds } });
  } else if (object(params) && fields(params)) {
    dispatch({ jsonrpc: "2.0", protocolVersion: version, id, method: value.method, params: {} });
  } else {
    failure(id, -32602, "Invalid parameters");
  }
}

function runKnowledge(engine: Knowledge, method: KnowledgeMethod, id: string, params: unknown): void {
  if (!ready) { failure(id,-32000,"Handshake required"); return; }
  if (work) { failure(id,-32002,"Knowledge engine busy"); return; }
  const active = { id, abort:new AbortController() };
  work = active;
  const deadline = setTimeout(() => active.abort.abort(new Error("deadline")),30_000);
  void engine.call(method,params,active.abort.signal).then((result) => {
    if (stopping) return;
    if (active.abort.signal.aborted) {
      failure(id,-32800,"Request cancelled");
      return;
    }
    const frame = JSON.stringify({ jsonrpc:"2.0", protocolVersion:version, id, success:true, result });
    if (Buffer.byteLength(frame) > maxFrame) { failure(id,-32603,"Response exceeded frame limit"); return; }
    if (!process.stdout.write(frame+"\n")) process.stdin.pause();
  }).catch((err: unknown) => {
    if (stopping) return;
    if (active.abort.signal.aborted) {
      const timedOut = active.abort.signal.reason instanceof Error && active.abort.signal.reason.message === "deadline";
      failure(id,timedOut?-32110:-32800,timedOut?"Embedding request deadline exceeded":"Request cancelled");
    } else if (knowledgeProtocol?.isInvalidParams(err)) failure(id,-32602,"Invalid parameters");
    else if (knowledgeProtocol && err instanceof knowledgeProtocol.KnowledgeError) failure(id,err.code,err.message);
    else failure(id,-32603,"Knowledge operation failed");
  }).finally(() => { clearTimeout(deadline); work = undefined; });
}

process.stdin.on("data", (chunk: Buffer) => {
  let start = 0;
  while (start < chunk.length && !stopping) {
    const newline = chunk.indexOf(10, start);
    const end = newline < 0 ? chunk.length : newline;
    if (size + end - start > maxFrame) {
      process.stderr.write("Radar sidecar rejected oversized input\n");
      stop(1);
      return;
    }
    chunk.copy(frame, size, start, end);
    size += end - start;
    if (newline < 0) break;
    receive(frame.subarray(0, size));
    size = 0;
    start = newline + 1;
  }
});
process.stdout.on("drain", () => { if (!stopping) process.stdin.resume(); });
process.stdout.on("error", () => stop(1));
process.stderr.on("error", () => stop(1));
process.stdin.on("error", () => stop(1));
process.stdin.on("end", () => stop(size === 0 ? 0 : 1));
process.on("SIGINT", () => stop());
process.on("SIGTERM", () => stop());
