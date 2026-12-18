import { DatabaseSync } from "node:sqlite";
import { createHash } from "node:crypto";
import { existsSync, lstatSync, mkdirSync, realpathSync } from "node:fs";
import { dirname, isAbsolute, join, parse, resolve } from "node:path";
import { KnowledgeError, parseVector } from "./embeddings.js";
import type { Profile } from "./embeddings.js";

export interface Chunk {
  id: string; documentId: string; repositoryId: string; sourcePath: string; index: number;
  content: string; label: string;
}
export interface ChunkInfo extends Omit<Chunk, "content"> {
  profileId: string; contentHash: string; createdAt: string; updatedAt: string;
}
export interface Filter { documentId?: string; repositoryId?: string; label?: string }
type Row = ChunkInfo & { vector: Uint8Array };
const columns = "id, document_id AS documentId, repository_id AS repositoryId, source_path AS sourcePath, chunk_index AS [index], label, profile_id AS profileId, content_hash AS contentHash, created_at AS createdAt, updated_at AS updatedAt";
const applicationID = 0x424f4252;
const maxFile = 96 * 1024 * 1024;

function dataPath(directory: string): string {
  if (!isAbsolute(directory) || directory !== resolve(directory) || directory === parse(directory).root ||
    process.platform === "win32" && !/^[A-Za-z]:\\/.test(directory)) throw new KnowledgeError(-32106);
  let ancestor = directory;
  while (!existsSync(ancestor)) {
    const parent = dirname(ancestor);
    if (parent === ancestor) throw new KnowledgeError(-32106);
    ancestor = parent;
  }
  if (realpathSync(ancestor) !== ancestor) throw new KnowledgeError(-32106);
  for (let parent = ancestor;; parent = dirname(parent)) {
    try {
      lstatSync(join(parent, ".git"));
      throw new KnowledgeError(-32106);
    } catch (err) {
      if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err;
    }
    if (dirname(parent) === parent) break;
  }
  mkdirSync(directory, { recursive: true, mode: 0o700 });
  if (realpathSync(directory) !== directory) throw new KnowledgeError(-32106);
  for (const suffix of ["", "-journal", "-wal", "-shm"]) {
    const file = join(directory, "radar.sqlite" + suffix);
    let info;
    try { info = lstatSync(file); } catch (err) {
      if ((err as NodeJS.ErrnoException).code === "ENOENT") continue;
      throw err;
    }
    if (!info.isFile() || info.nlink !== 1 || info.size > maxFile || realpathSync(file) !== file) throw new KnowledgeError(-32106);
  }
  return join(directory, "radar.sqlite");
}

export class Storage {
  private db?: DatabaseSync;
  constructor(private readonly directory: string) {}
  close(): void { this.db?.close(); this.db = undefined; }

  private open(): DatabaseSync {
    if (this.db) return this.db;
    const db = new DatabaseSync(dataPath(this.directory), { enableForeignKeyConstraints: true });
    try {
      db.exec("PRAGMA busy_timeout=1000; PRAGMA trusted_schema=OFF; BEGIN IMMEDIATE");
      const app = db.prepare("PRAGMA application_id").get()?.application_id;
      const version = db.prepare("PRAGMA user_version").get()?.user_version;
      if (app === 0 && version === 0 && !db.prepare("SELECT 1 FROM sqlite_schema LIMIT 1").get()) {
        db.exec("PRAGMA application_id=" + applicationID + "; PRAGMA user_version=1");
        db.exec(`
          CREATE TABLE collections(name TEXT PRIMARY KEY, profile_id TEXT NOT NULL, profile TEXT NOT NULL,
            UNIQUE(name, profile_id)) STRICT;
          CREATE TABLE chunks(
            collection TEXT NOT NULL, id TEXT NOT NULL, document_id TEXT NOT NULL, repository_id TEXT NOT NULL,
            source_path TEXT NOT NULL, chunk_index INTEGER NOT NULL CHECK(chunk_index >= 0), content TEXT NOT NULL,
            label TEXT NOT NULL, profile_id TEXT NOT NULL, content_hash TEXT NOT NULL,
            created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
            vector BLOB NOT NULL CHECK(length(vector)=3072),
            PRIMARY KEY(collection,id),
            FOREIGN KEY(collection,profile_id) REFERENCES collections(name,profile_id)) STRICT;
          CREATE INDEX by_document ON chunks(collection,document_id);
          CREATE INDEX by_repository ON chunks(collection,repository_id,label);
        `);
      } else if (app !== applicationID || version !== 1) throw new KnowledgeError(-32106);
      if (db.prepare("PRAGMA quick_check(1)").get()?.quick_check !== "ok") throw new KnowledgeError(-32106);
      const pageSize = Number(db.prepare("PRAGMA page_size").get()?.page_size);
      db.exec("PRAGMA max_page_count=" + Math.floor(maxFile / pageSize) + "; COMMIT");
      this.db = db;
      return db;
    } catch (err) { db.close(); throw err; }
  }

  health() { this.open(); return { status: "ok" } as const; }

  private write<T>(run: (db: DatabaseSync) => T): T {
    const db = this.open();
    db.exec("BEGIN IMMEDIATE");
    try { const result = run(db); db.exec("COMMIT"); return result; }
    catch (err) { db.exec("ROLLBACK"); throw err; }
  }

  ensure(name: string, profile: Profile) {
    return this.write((db) => {
      const row = db.prepare("SELECT profile_id, profile FROM collections WHERE name=?").get(name);
      if (row) {
        if (row.profile_id !== profile.id || row.profile !== JSON.stringify(profile)) throw new KnowledgeError(-32105);
      } else {
        if (Number(db.prepare("SELECT count(*) AS count FROM collections").get()?.count) >= 32) throw new KnowledgeError(-32109);
        db.prepare("INSERT INTO collections VALUES (?,?,?)").run(name, profile.id, JSON.stringify(profile));
      }
      return { profile };
    });
  }

  private check(name: string, profile?: Profile) {
    const db = this.open();
    const row = db.prepare("SELECT profile_id,profile FROM collections WHERE name=?").get(name);
    if (!row) throw new KnowledgeError(-32107);
    if (profile && (row.profile_id !== profile.id || row.profile !== JSON.stringify(profile))) throw new KnowledgeError(-32105);
    return db;
  }

  checkProfile(name: string, profile: Profile): void { this.check(name,profile); }

  put(name: string, profile: Profile, chunk: Chunk, vector: string) {
    const bytes = parseVector(vector);
    return this.write((db) => {
      this.check(name, profile);
      if (db.prepare("SELECT 1 FROM chunks WHERE collection=? AND id=?").get(name,chunk.id)) throw new KnowledgeError(-32108);
      if (Number(db.prepare("SELECT count(*) AS count FROM chunks WHERE collection=?").get(name)?.count) >= 4096 ||
          Number(db.prepare("SELECT count(*) AS count FROM chunks").get()?.count) >= 8192) throw new KnowledgeError(-32109);
      const now = new Date().toISOString();
      const hash = createHash("sha256").update(chunk.content).digest("hex");
      db.prepare("INSERT INTO chunks VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)").run(name,chunk.id,chunk.documentId,chunk.repositoryId,
        chunk.sourcePath,chunk.index,chunk.content,chunk.label,profile.id,hash,now,now,bytes);
      return this.get(name, chunk.id);
    });
  }

  get(name: string, id: string) {
    const row = this.check(name).prepare("SELECT " + columns + " FROM chunks WHERE collection=? AND id=?").get(name,id);
    if (!row) throw new KnowledgeError(-32107);
    return { chunk: row as unknown as ChunkInfo };
  }

  delete(name: string, documentId: string) {
    return this.write((db) => {
      this.check(name);
      return { deleted: Number(db.prepare("DELETE FROM chunks WHERE collection=? AND document_id=?").run(name,documentId).changes) };
    });
  }

  search(name: string, profile: Profile, vector: string, filter: Filter, limit: number) {
    const query = parseVector(vector);
    const db = this.check(name, profile);
    const rows = db.prepare("SELECT " + columns + ", vector FROM chunks WHERE collection=? AND profile_id=? AND" +
      " (? IS NULL OR document_id=?) AND (? IS NULL OR repository_id=?) AND (? IS NULL OR label=?) LIMIT 4097").iterate(
      name,profile.id,filter.documentId ?? null,filter.documentId ?? null,filter.repositoryId ?? null,filter.repositoryId ?? null,
      filter.label ?? null, filter.label ?? null);
    const matches: { chunk: ChunkInfo; score: number }[] = [];
    let scanned = 0;
    for (const row of rows) {
      if (++scanned > 4096) throw new KnowledgeError(-32109);
      const { vector, ...chunk } = row as unknown as Row;
      if (!(vector instanceof Uint8Array) || vector.byteLength !== query.byteLength) throw new KnowledgeError(-32106);
      const values = Buffer.from(vector.buffer, vector.byteOffset, vector.byteLength);
      let score = 0;
      let norm = 0;
      for (let i = 0; i < query.length; i += 4) {
        const value = values.readFloatLE(i);
        score += query.readFloatLE(i)*value;
        norm += value*value;
      }
      if (!Number.isFinite(score) || !Number.isFinite(norm) || Math.abs(norm-1)>0.0001) throw new KnowledgeError(-32106);
      matches.push({ chunk, score: Math.max(-1,Math.min(1,score)) });
      matches.sort((a,b) => b.score-a.score || (a.chunk.id < b.chunk.id ? -1 : 1));
      if (matches.length > limit) matches.pop();
    }
    return { matches };
  }
}
