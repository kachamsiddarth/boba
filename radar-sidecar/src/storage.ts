import { DatabaseSync } from "node:sqlite";
import { createHash } from "node:crypto";
import { existsSync, lstatSync, mkdirSync, realpathSync } from "node:fs";
import { dirname, isAbsolute, join, parse, resolve } from "node:path";
import { KnowledgeError, parseVector } from "./embeddings.js";
import type { Profile } from "./embeddings.js";
import { hash } from "./chunks.js";
import type { Span } from "./chunks.js";

export interface Chunk {
  id: string; documentId: string; repositoryId: string; sourcePath: string; index: number;
  content: string; label: string;
}
export interface ChunkInfo extends Omit<Chunk, "content"> {
  profileId: string; contentHash: string; createdAt: string; updatedAt: string;
}
export interface Filter { documentId?: string; repositoryId?: string; label?: string }
type Row = ChunkInfo & { vector: Uint8Array };
export interface RetrievalFilter { path?: string; language?: string; documentId?: string; omitDismissed?: boolean }
export interface Candidate {
  repositoryId: string; path: string; chunkId: string; fingerprint: string; language: string;
  startLine: number; endLine: number; score: number;
}
export type CandidateKey = Pick<Candidate, "repositoryId" | "chunkId" | "fingerprint">;
export type Preference = "pin" | "unpin" | "dismiss";
export const candidateCeiling = 24;
const columns = "id, document_id AS documentId, repository_id AS repositoryId, source_path AS sourcePath, chunk_index AS [index], label, profile_id AS profileId, content_hash AS contentHash, created_at AS createdAt, updated_at AS updatedAt";
const applicationID = 0x424f4252;
const maxFile = 96 * 1024 * 1024;

function cosine(query: Buffer, vector: Uint8Array): number {
  if (!(vector instanceof Uint8Array) || vector.byteLength !== query.byteLength) throw new KnowledgeError(-32106);
  const values = Buffer.from(vector.buffer, vector.byteOffset, vector.byteLength);
  let score = 0, norm = 0;
  for (let i = 0; i < query.length; i += 4) {
    const value = values.readFloatLE(i);
    score += query.readFloatLE(i) * value;
    norm += value * value;
  }
  if (!Number.isFinite(score) || !Number.isFinite(norm) || Math.abs(norm - 1) > 0.0001) throw new KnowledgeError(-32106);
  return Math.max(-1, Math.min(1, score));
}

function ascending(a: string, b: string): number {
  return a < b ? -1 : a > b ? 1 : 0;
}

function hasPreferences(db: DatabaseSync): boolean {
  return db.prepare("SELECT 1 FROM sqlite_schema WHERE type='table' AND name='radar_preferences'").get() !== undefined;
}

function indexedSelection(db: DatabaseSync, repositories: string[], filter: RetrievalFilter) {
  return {
    sql: `
      FROM chunks c JOIN indexed_files f ON f.collection=c.collection AND f.document_id=c.document_id
      WHERE c.collection IN (${repositories.map(() => "?").join(",")})
        AND (? IS NULL OR f.source_path=?) AND (? IS NULL OR f.language=?)
        AND (? IS NULL OR f.document_id=?)
        ${filter.omitDismissed && hasPreferences(db) ? `AND NOT EXISTS (
          SELECT 1 FROM radar_preferences p WHERE p.repository=c.collection AND p.chunk=c.id
            AND p.fingerprint=f.fingerprint AND p.kind='dismiss')` : ""}
    `,
    args: [...repositories, filter.path ?? null, filter.path ?? null, filter.language ?? null, filter.language ?? null,
      filter.documentId ?? null, filter.documentId ?? null],
  };
}

function dataPath(directory: string, create = true): string {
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
  if (!create && ancestor !== directory) return join(directory, "radar.sqlite");
  if (create) mkdirSync(directory, { recursive: true, mode: 0o700 });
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
      } else if (app !== applicationID || (version !== 1 && version !== 2 && version !== 3)) throw new KnowledgeError(-32106);
      if (version === 0 || version === 1) db.exec(`
        CREATE TABLE indexed_repositories(collection TEXT PRIMARY KEY REFERENCES collections(name)) STRICT;
        CREATE TABLE indexed_files(collection TEXT NOT NULL REFERENCES indexed_repositories(collection),
          document_id TEXT NOT NULL, fingerprint TEXT NOT NULL, source_path TEXT NOT NULL, language TEXT NOT NULL,
          PRIMARY KEY(collection,document_id)) STRICT;
        ALTER TABLE chunks ADD COLUMN start_line INTEGER NOT NULL DEFAULT 0;
        ALTER TABLE chunks ADD COLUMN end_line INTEGER NOT NULL DEFAULT 0;
      `);
      if (version !== 3) db.exec(`
        ALTER TABLE indexed_repositories ADD COLUMN generation TEXT NOT NULL DEFAULT '';
        PRAGMA user_version=3;
      `);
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

  private readIndexed<T>(empty: T, run: (db: DatabaseSync) => T): T {
    const path = dataPath(this.directory, false);
    if (!lstatSync(path, { throwIfNoEntry: false })) return empty;
    const db = new DatabaseSync(path, {readOnly: true});
    try {
      db.exec("PRAGMA busy_timeout=1000; PRAGMA trusted_schema=OFF");
      const app = db.prepare("PRAGMA application_id").get()?.application_id;
      const version = db.prepare("PRAGMA user_version").get()?.user_version;
      if (app !== applicationID || (version !== 1 && version !== 2 && version !== 3)) throw new KnowledgeError(-32106);
      return version === 1 ? empty : run(db);
    } finally {
      db.close();
    }
  }

  ensure(name: string, profile: Profile) {
    return this.write((db) => {
      if (this.isIndexed(name)) throw new KnowledgeError(-32105);
      this.ensureCollection(db,name,profile);
      return { profile };
    });
  }

  private ensureCollection(db: DatabaseSync, name: string, profile: Profile): void {
    const row = db.prepare("SELECT profile_id, profile FROM collections WHERE name=?").get(name);
    if (row) {
      if (row.profile_id !== profile.id || row.profile !== JSON.stringify(profile)) throw new KnowledgeError(-32105);
    } else {
      if (Number(db.prepare("SELECT count(*) AS count FROM collections").get()?.count) >= 32) throw new KnowledgeError(-32109);
      db.prepare("INSERT INTO collections VALUES (?,?,?)").run(name, profile.id, JSON.stringify(profile));
    }
  }

  isIndexed(name: string): boolean {
    return !!this.open().prepare("SELECT 1 FROM indexed_repositories WHERE collection=?").get(name);
  }

  ensureIndex(repo: string, profile: Profile, generation: string) {
    return this.write((db) => {
      if (!this.isIndexed(repo)) {
        if (db.prepare("SELECT 1 FROM collections WHERE name=?").get(repo)) throw new KnowledgeError(-32105);
        this.ensureCollection(db,repo,profile);
        db.prepare("INSERT INTO indexed_repositories VALUES (?,?)").run(repo,generation);
      }
      this.check(repo,profile);
      db.prepare("UPDATE indexed_repositories SET generation=? WHERE collection=?").run(generation,repo);
      return { profile };
    });
  }

  private indexDB(repo: string, profile: Profile): DatabaseSync {
    if (!this.isIndexed(repo)) throw new KnowledgeError(-32107);
    return this.check(repo,profile);
  }

  inventory(repo: string, profile: Profile, after: string) {
    return { files: this.indexDB(repo,profile).prepare(
      "SELECT document_id AS documentId,fingerprint,source_path AS path FROM indexed_files WHERE collection=? AND document_id>? ORDER BY document_id LIMIT 32",
    ).all(repo,after) };
  }

  private compareFile(db: DatabaseSync, repo: string, id: string, expected: string): void {
    const previous = db.prepare("SELECT fingerprint FROM indexed_files WHERE collection=? AND document_id=?").get(repo,id);
    if ((previous?.fingerprint ?? "") !== expected) throw new KnowledgeError(-32113);
  }

  private checkGeneration(db: DatabaseSync, repo: string, generation: string): void {
    const row = db.prepare("SELECT generation FROM indexed_repositories WHERE collection=?").get(repo);
    if (!generation || row?.generation !== generation) throw new KnowledgeError(-32113);
  }

  private capacity(db: DatabaseSync, collection: string, extra: number): void {
    if (Number(db.prepare("SELECT count(*) AS count FROM chunks WHERE collection=?").get(collection)?.count) + extra > 4096 ||
        Number(db.prepare("SELECT count(*) AS count FROM chunks").get()?.count) + extra > 8192) throw new KnowledgeError(-32109);
  }

  replaceFile(repo: string, profile: Profile, id: string, expected: string, fingerprint: string, sourcePath: string,
    language: string, spans: Span[], vectors: string[], generation: string) {
    if (spans.length !== vectors.length) throw new KnowledgeError(-32103);
    const encoded = vectors.map(parseVector);
    return this.write((db) => {
      this.indexDB(repo,profile);
      this.checkGeneration(db,repo,generation);
      this.compareFile(db,repo,id,expected);
      if (!expected && Number(db.prepare("SELECT count(*) AS count FROM indexed_files WHERE collection=?").get(repo)?.count) >= 4096) {
        throw new KnowledgeError(-32109);
      }
      db.prepare("DELETE FROM chunks WHERE collection=? AND document_id=?").run(repo,id);
      this.capacity(db,repo,spans.length);
      const now = new Date().toISOString();
      const insert = db.prepare("INSERT INTO chunks VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)");
      spans.forEach((part,i) => insert.run(repo,hash(id+":"+i),id,repo,sourcePath,i,part.content,language,
        profile.id,hash(part.content),now,now,encoded[i],part.startLine,part.endLine));
      db.prepare(`INSERT INTO indexed_files VALUES (?,?,?,?,?)
        ON CONFLICT(collection,document_id) DO UPDATE SET fingerprint=excluded.fingerprint,
        source_path=excluded.source_path,language=excluded.language`).run(repo,id,fingerprint,sourcePath,language);
      return { chunks: spans.length };
    });
  }

  removeFile(repo: string, profile: Profile, id: string, expected: string, generation: string, verifyFilesystem: () => void) {
    return this.write((db) => {
      this.indexDB(repo,profile);
      this.checkGeneration(db,repo,generation);
      this.compareFile(db,repo,id,expected);
      verifyFilesystem();
      const count = db.prepare("DELETE FROM chunks WHERE collection=? AND document_id=?").run(repo,id).changes;
      db.prepare("DELETE FROM indexed_files WHERE collection=? AND document_id=?").run(repo,id);
      verifyFilesystem();
      return { chunks: Number(count) };
    });
  }

  fileSpans(repo: string, profile: Profile, id: string) {
    const db = this.indexDB(repo,profile);
    const metadata = db.prepare("SELECT source_path AS sourcePath, language FROM indexed_files WHERE collection=? AND document_id=?").get(repo,id);
    if (!metadata) throw new KnowledgeError(-32107);
    return { repositoryId:repo, sourcePath: String(metadata.sourcePath), language: String(metadata.language),
      spans: db.prepare(`SELECT start_line AS startLine, end_line AS endLine
        FROM chunks WHERE collection=? AND document_id=? ORDER BY chunk_index LIMIT 64`).all(repo,id) };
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
      if (this.isIndexed(name)) throw new KnowledgeError(-32105);
      this.check(name, profile);
      if (db.prepare("SELECT 1 FROM chunks WHERE collection=? AND id=?").get(name,chunk.id)) throw new KnowledgeError(-32108);
      this.capacity(db,name,1);
      const now = new Date().toISOString();
      const hash = createHash("sha256").update(chunk.content).digest("hex");
      db.prepare("INSERT INTO chunks VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,0,0)").run(name,chunk.id,chunk.documentId,chunk.repositoryId,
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
      if (this.isIndexed(name)) throw new KnowledgeError(-32105);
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
      matches.push({ chunk, score: cosine(query, vector) });
      matches.sort((a,b) => b.score-a.score || (a.chunk.id < b.chunk.id ? -1 : 1));
      if (matches.length > limit) matches.pop();
    }
    return { matches };
  }

  hasIndexedCandidates(repositories: string[], filter: RetrievalFilter): boolean {
    return this.readIndexed(false, (db) => {
      const {sql, args} = indexedSelection(db, repositories, filter);
      return db.prepare(`SELECT 1 ${sql} LIMIT 1`).get(...args) !== undefined;
    });
  }

  indexedCandidates(repositories: string[], profile: Profile, vector: string, filter: RetrievalFilter) {
    const query = parseVector(vector);
    return this.readIndexed({ candidates: [] as Candidate[], candidateCeilingReached: false }, (db) => {
      const {sql, args} = indexedSelection(db, repositories, filter);
      const rows = db.prepare(`
        SELECT c.collection AS repositoryId, f.source_path AS path, c.id AS chunkId,
          f.fingerprint, f.language, c.start_line AS startLine, c.end_line AS endLine, c.vector
        ${sql} AND c.profile_id=? LIMIT 8193
      `).iterate(...args, profile.id);
      const candidates: Candidate[] = [];
      let scanned = 0;
      for (const row of rows) {
        if (++scanned > 8192) throw new KnowledgeError(-32109);
        const { vector, ...candidate } = row as unknown as Omit<Candidate,"score"> & { vector: Uint8Array };
        candidates.push({ ...candidate, score: cosine(query, vector) });
        candidates.sort((a,b) => b.score-a.score || ascending(a.repositoryId,b.repositoryId) ||
          ascending(a.path,b.path) || a.startLine-b.startLine || a.endLine-b.endLine || ascending(a.chunkId,b.chunkId));
        if (candidates.length > candidateCeiling) candidates.pop();
      }
      return { candidates, candidateCeilingReached: scanned >= candidateCeiling };
    });
  }

  indexedBodies(keys: CandidateKey[]) {
    type Body = {content: string; contentHash: string} | null;
    return this.readIndexed({ bodies: keys.map((): Body => null) }, (db) => {
      const statement = db.prepare(`
        SELECT c.content, c.content_hash AS contentHash
        FROM chunks c JOIN indexed_files f ON f.collection=c.collection AND f.document_id=c.document_id
        WHERE c.collection=? AND c.id=? AND f.fingerprint=?
      `);
      return { bodies: keys.map(({repositoryId, chunkId, fingerprint}) => {
        const row = statement.get(repositoryId, chunkId, fingerprint);
        if (!row) return null;
        if (typeof row.content !== "string" || typeof row.contentHash !== "string") throw new KnowledgeError(-32106);
        return { content: row.content, contentHash: row.contentHash };
      }) };
    });
  }

  setPreference(kind: Preference, reference: Candidate) {
    return this.write((db) => {
      db.exec(`CREATE TABLE IF NOT EXISTS radar_preferences(
        repository TEXT NOT NULL, chunk TEXT NOT NULL, fingerprint TEXT NOT NULL,
        kind TEXT NOT NULL CHECK(kind IN ('pin','dismiss')), reference TEXT NOT NULL,
        PRIMARY KEY(repository,chunk,fingerprint)) STRICT`);
      const tuple = [reference.repositoryId, reference.chunkId, reference.fingerprint];
      if (kind === "unpin") {
        db.prepare("DELETE FROM radar_preferences WHERE repository=? AND chunk=? AND fingerprint=? AND kind='pin'").run(...tuple);
      } else {
        if (!db.prepare("SELECT 1 FROM radar_preferences WHERE repository=? AND chunk=? AND fingerprint=?").get(...tuple) &&
          Number(db.prepare("SELECT count(*) AS count FROM radar_preferences").get()?.count) >= 1024) throw new KnowledgeError(-32109);
        db.prepare(`INSERT INTO radar_preferences VALUES (?,?,?,?,?)
          ON CONFLICT(repository,chunk,fingerprint) DO UPDATE SET kind=excluded.kind,reference=excluded.reference`)
          .run(...tuple,kind,JSON.stringify(reference));
      }
      return {status:"ok"} as const;
    });
  }

  pins(repositories: string[], offset: number) {
    return this.readIndexed({ references: [] as Candidate[], more: false }, (db) => {
      if (!hasPreferences(db)) return {references: [], more: false};
      const rows = db.prepare(`SELECT reference FROM radar_preferences WHERE kind='pin'
        AND repository IN (${repositories.map(() => "?").join(",")})
        ORDER BY repository,chunk,fingerprint LIMIT 9 OFFSET ?`).all(...repositories,offset);
      return {references: rows.slice(0,8).map(row => JSON.parse(String(row.reference)) as Candidate), more: rows.length > 8};
    });
  }

  repositoryStats(repositories: string[]) {
    return this.readIndexed({repositories: [] as Record<string, unknown>[]}, (db) => ({
      repositories: db.prepare(`
        SELECT r.collection AS repositoryId, COUNT(f.document_id) AS files
        FROM indexed_repositories r LEFT JOIN indexed_files f ON f.collection=r.collection
        WHERE r.collection IN (${repositories.map(() => "?").join(",")})
        GROUP BY r.collection ORDER BY r.collection`).all(...repositories),
    }));
  }
}
