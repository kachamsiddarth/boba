import { createHash } from "node:crypto";

export interface Span { content: string; startLine: number; endLine: number }
export const chunkerVersion = 1;
export const maxFileBytes = 8192;
const maxChunkBytes = 448;

// The Go parser supplies top-level declaration boundaries. Markdown headings
// are recognized here, outside fenced code blocks.
export function splitSource(source: string, language: string, starts: number[]): Span[] {
  const cuts = new Set(starts);
  const lines = source.replace(/\r\n/g, "\n").split("\n");
  if (language === "markdown") {
    let fence: string | undefined;
    for (let i = 0; i < lines.length; i++) {
      const marker = /^ {0,3}(`{3,}|~{3,})(.*)$/.exec(lines[i]);
      if (marker && !fence) fence = marker[1];
      else if (marker && fence && marker[1][0] === fence[0] &&
          marker[1].length >= fence.length && !marker[2].trim()) fence = undefined;
      else if (!fence && /^ {0,3}#{1,6}(?:\s|$)/.test(lines[i])) cuts.add(i + 1);
    }
  }
  const spans: Span[] = [];
  let content = "", size = 0, start = 1, end = 1;
  function flush() {
    if (content.trim()) spans.push({ content, startLine: start, endLine: end });
    content = ""; size = 0;
  }
  for (let i = 0; i < lines.length; i++) {
    const line = i + 1;
    if (cuts.has(line)) flush();
    const text = lines[i] + (i + 1 < lines.length ? "\n" : "");
    const bytes = Buffer.byteLength(text);
    if (size && size + bytes > maxChunkBytes) flush();
    for (const character of text) {
      const width = Buffer.byteLength(character);
      if (size + width > maxChunkBytes) flush();
      if (!size) start = line;
      content += character;
      size += width;
      end = line;
    }
  }
  flush();
  return spans;
}

export function hash(value: string | Buffer): string {
  return createHash("sha256").update(value).digest("hex");
}
