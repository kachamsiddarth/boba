export const version = 1;
export const maxFrame = 16 * 1024;
export const maxPending = 32;
export const methods = [
  "system.handshake", "system.health", "system.ping", "system.shutdown", "diagnostic.delay",
] as const;
export type Method = typeof methods[number];
type Empty = Record<string, never>;
type Delay = { milliseconds: number };
export type Request = {
  jsonrpc: "2.0";
  protocolVersion: number;
  id: string;
} & ({ method: "diagnostic.delay"; params: Delay } | {
  method: Exclude<Method, "diagnostic.delay">; params: Empty;
});
export type Cancel = {
  jsonrpc: "2.0"; protocolVersion: number; method: "$/cancelRequest"; params: { id: string };
};
type Result = { protocolVersion: number; methods: readonly string[] } |
  { status: "ok" } | { message: "pong" } | { stopped: true } | { elapsed: true } | KnowledgeResult;
export type Response = {
  jsonrpc: "2.0"; protocolVersion: number; id: string | null;
} & ({ success: true; result: Result } | { success: false; error: { code: number; message: string } });

export function object(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
export function fields(value: Record<string, unknown>, ...names: string[]): boolean {
  return Object.keys(value).length === names.length && names.every((name) => Object.hasOwn(value, name));
}
export function validID(value: unknown): value is string {
  return typeof value === "string" && /^[1-9][0-9]{0,19}$/.test(value);
}
export function isMethod(value: unknown): value is Method {
  return methods.some((method) => method === value);
}
import type { KnowledgeResult } from "./knowledge.js";
