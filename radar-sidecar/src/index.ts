import { Console } from "node:console";
import { fields, isMethod, maxFrame, maxPending, methods, object, validID, version } from "./protocol.js";
import type { Request, Response } from "./protocol.js";

// Install before loading any future optional runtime dependencies.
globalThis.console = new Console({ stdout: process.stderr, stderr: process.stderr });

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
      reply({ protocolVersion: version, methods });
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
