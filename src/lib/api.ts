import type { DbxAiModel, DbxConnectionSummary } from "./dbx";

export interface TeamConfig {
  version: number;
  dialect: "postgres" | "oracle";
  baseDir?: string;
  databases?: string[];
  databaseSchemas?: Record<string, string[]>;
  schemas: {
    include?: string[];
    exclude?: string[];
  };
  objects: {
    types?: string[];
    includePatterns?: string[];
    excludePatterns?: string[];
    includeImplicitIndexes?: boolean;
  };
  normalization: {
    stripTablespace: boolean;
    stripStorage: boolean;
    stripOwner: boolean;
    lineEnding: "lf" | "crlf";
  };
  branchGuards?: Record<string, { blockedBranches?: string[]; warnOnly?: boolean }>;
  lockfile?: boolean;
}

export interface LockfileSummary {
  exists: boolean;
  objectCount: number;
  dialect?: string;
  defaultDatabase?: string;
  fileHash?: string;
}

export interface WorkspaceMapping {
  id: string;
  name: string;
  connectionId: string;
  dialect: "postgres" | "oracle";
  repoPath: string;
  environment: string;
  defaultDatabase?: string;
  pollingEnabled: boolean;
  pollingSeconds: number;
  useDirectConn: boolean;
}

export interface QueryStep {
  id: string;
  purpose: string;
  sql: string;
  database?: string;
  schema?: string;
  maxRows?: number;
}

export interface QueryResultPayload {
  stepId: string;
  columns: string[];
  rows: unknown[][];
  truncated?: boolean;
  error?: string;
}

export interface FileFailure {
  path: string;
  error: string;
}

/** Deletions the sidecar held back until the user confirms them. */
export interface PendingDelete {
  token: string;
  database: string;
  reason: "no_match" | "mass_delete" | "oracle_visibility";
  count: number;
  tracked: number;
  sample: string[];
}

export interface SyncReport {
  workspaceId: string;
  added: string[];
  updated: string[];
  deleted: string[];
  conflicts?: string[];
  unchanged: number;
  /** PG trigger files moved from <trigger>.sql to <table>__<trigger>.sql. */
  renamed?: number;
  skippedDelete?: boolean;
  /** Files that could not be written or removed; the next sync retries them. */
  failed?: FileFailure[];
  pendingDelete?: PendingDelete;
  /** One entry per database, collected by runHostSync. */
  pendingDeletes?: PendingDelete[];
  durationMs: number;
}

/** Appends conflicts and failed files of one step to an aggregated report. */
function absorbIssues(total: SyncReport, rep: SyncReport): void {
  if (rep.conflicts?.length) total.conflicts = [...(total.conflicts || []), ...rep.conflicts];
  if (rep.failed?.length) total.failed = [...(total.failed || []), ...rep.failed];
  if (rep.renamed) total.renamed = (total.renamed || 0) + rep.renamed;
}

/** Applies held-back deletions after the user confirmed them. */
export function confirmPendingDelete(workspaceId: string, pd: PendingDelete): Promise<SyncReport> {
  return invoke<SyncReport>(
    "dbsync/apply/confirmDeletes",
    { workspaceId, database: pd.database, token: pd.token },
    120000,
  );
}

export type ChangeOrigin = "mine" | "external" | "mine_on_external" | "conflict";

export interface FileChange {
  path: string;
  origPath?: string;
  status: string;
  staged: boolean;
  untracked?: boolean;
  origin?: ChangeOrigin;
  conflictReason?: string;
}

export interface RepoStatus {
  isRepo: boolean;
  hasHead?: boolean;
  branch: string;
  upstream?: string;
  ahead: number;
  behind: number;
  staged: FileChange[];
  unstaged: FileChange[];
  hasRemote: boolean;
}

export interface BranchGuardState {
  blocked: boolean;
  warnOnly: boolean;
  pattern: string;
  env: string;
  branch: string;
}

export interface GitStatusResponse {
  status: RepoStatus;
  branchGuard?: BranchGuardState;
  suggestedCommit?: string;
  lockfile?: {
    enabled: boolean;
    exists: boolean;
    objectCount: number;
    hydrated?: boolean;
    mergedCount?: number;
  };
}

export interface BranchInfo {
  current: string;
  local: string[];
  remote: string[];
}

export interface RemoteInfo {
  name: string;
  fetchUrl: string;
  pushUrl?: string;
}

export interface FuzzyMatch {
  item: {
    key: string;
    path: string;
    schema: string;
    type: string;
    name: string;
    database?: string;
  };
  score: number;
  positions?: number[];
}

export interface ContentHit {
  path: string;
  lineNumber: number;
  line: string;
}

export interface PendingDDLEvent {
  database?: string;
  parsed: {
    action: string;
    type?: string;
    schema?: string;
    name?: string;
    /** Table of a PG trigger. */
    table?: string;
    needsSchemaReconcile: boolean;
  };
}

export interface DriftItem {
  key: string;
  path: string;
  database?: string;
  schema: string;
  type: string;
  name: string;
  kind: "added" | "modified" | "deleted";
  expectedHash?: string;
  localHash?: string;
  reason?: string;
  replaceable?: boolean;
  deployOrder?: number;
  phase?: string;
}

export interface DriftReport {
  workspaceId: string;
  totalTracked: number;
  addedCount: number;
  modifiedCount: number;
  deletedCount: number;
  items: DriftItem[];
  durationMs: number;
  scanMode?: "git-fast" | "git-backfill" | "full-disk";
  filesRead?: number;
}

export interface PreviewSection {
  path: string;
  startLine: number;
  endLine: number;
  statementCount: number;
  hasWarning?: boolean;
  hasDestructive?: boolean;
  warnings?: string[];
}

export interface DeployPreview {
  dialect: "postgres" | "oracle";
  sql: string;
  statementCount: number;
  warnings: string[];
  filesIncluded: string[];
  sections?: PreviewSection[];
  hasDestructive: boolean;
  generatedAt: string;
  durationMs?: number;
}

export const ALL_OBJECT_TYPES = [
  "tables",
  "views",
  "materialized_views",
  "indexes",
  "triggers",
  "procedures",
  "functions",
  "packages",
  "package_bodies",
  "sequences",
  "types",
] as const;

export function invoke<T = unknown>(
  method: string,
  params?: Record<string, unknown>,
  timeoutMs = 30000,
): Promise<T> {
  return window.dbxPlugin.invoke<T>(method, params, { timeoutMs });
}

/**
 * Splits a list of relative file paths into byte-size-capped chunks (default 150 KB)
 * so bulk Git RPCs (`stage`, `unstage`, `discard`) never exceed the DBX bridge size limit.
 */
export function chunkPathsByBytes(paths: string[], maxBytes = 150_000): string[][] {
  if (paths.length === 0) return [];
  const chunks: string[][] = [];
  let cur: string[] = [];
  let bytes = 0;
  for (const p of paths) {
    const est = p.length + 4;
    if (cur.length > 0 && bytes + est > maxBytes) {
      chunks.push(cur);
      cur = [];
      bytes = 0;
    }
    cur.push(p);
    bytes += est;
  }
  if (cur.length > 0) chunks.push(cur);
  return chunks;
}

export async function listConnections(): Promise<DbxConnectionSummary[]> {
  const api = window.dbxPlugin;
  if (!api?.capabilities?.connectionsApi) return [];
  if (api.connections?.list) return api.connections.list();
  if (api.getConnections) return api.getConnections();
  return [];
}

export function normalizeDialect(raw?: string): "postgres" | "oracle" {
  const d = (raw || "").toLowerCase();
  if (d.includes("ora")) return "oracle";
  return "postgres";
}

export interface SyncLogEntry {
  id: number;
  ts: string;
  level: "info" | "step" | "ok" | "warn" | "err";
  scope: string;
  message: string;
  elapsedMs?: number;
}

export interface SyncRunOptions {
  onProgress?: (msg: string, percent?: number) => void;
  onLog?: (entry: Omit<SyncLogEntry, "id" | "ts">) => void;
  isCancelled?: () => boolean;
}

async function runQueryStep(
  connectionId: string,
  step: QueryStep,
  timeoutMs = 60000,
): Promise<{ payload: QueryResultPayload; elapsedMs: number }> {
  const api = window.dbxPlugin;
  if (!api?.capabilities?.dataApi || !api.queryData) {
    throw new Error("DBX Host API host.data:read is unavailable on this host.");
  }
  const t0 = performance.now();
  const res = await api.queryData({
    connectionId,
    database: step.database || undefined,
    schema: step.schema || undefined,
    sql: step.sql,
    maxRows: step.maxRows || 5000,
    timeoutMs,
  });
  const elapsedMs = Math.round(res.elapsedMs || performance.now() - t0);
  return {
    payload: {
      stepId: step.id,
      columns: res.columns.map((c) => c.name),
      rows: res.rows,
      truncated: res.truncated,
    },
    elapsedMs,
  };
}

/**
 * Discovers schemas for a single database (skips pg_databases query used only in Settings).
 */
export async function discoverSchemasOnly(
  ws: WorkspaceMapping,
  database?: string,
): Promise<string[]> {
  const plan = await invoke<{ steps: QueryStep[] }>("dbsync/plan/discovery", {
    workspaceId: ws.id,
    database: database || ws.defaultDatabase || "",
  });
  const schemaStep = plan.steps.find((s) => s.purpose === "schemas");
  if (!schemaStep) return [];
  const { payload: res } = await runQueryStep(ws.connectionId, schemaStep);
  return res.rows.map((r) => String(r[0] ?? "")).filter(Boolean);
}

/**
 * Runs async work across items with bounded concurrency while preserving order on error propagation.
 */
async function runWithConcurrency<T>(
  items: T[],
  concurrency: number,
  worker: (item: T, idx: number) => Promise<void>,
): Promise<void> {
  const limit = Math.max(1, Math.min(concurrency, items.length));
  let cursor = 0;
  let firstErr: unknown = null;
  const runners = Array.from({ length: limit }, async () => {
    while (true) {
      if (firstErr) return;
      const idx = cursor++;
      if (idx >= items.length) return;
      try {
        await worker(items[idx], idx);
      } catch (e) {
        if (!firstErr) firstErr = e;
        return;
      }
    }
  });
  await Promise.all(runners);
  if (firstErr) throw firstErr;
}

/**
 * Discovers available databases (PostgreSQL) and schemas for the settings checklist.
 */
export async function discoverDatabaseScope(
  ws: WorkspaceMapping,
  database?: string,
): Promise<{ databases: string[]; schemas: string[] }> {
  const plan = await invoke<{ steps: QueryStep[] }>("dbsync/plan/discovery", {
    workspaceId: ws.id,
    database: database || ws.defaultDatabase || "",
  });
  const databases: string[] = [];
  const schemas: string[] = [];
  for (const step of plan.steps) {
    const { payload: res } = await runQueryStep(ws.connectionId, step);
    const values = res.rows.map((r) => String(r[0] ?? "")).filter(Boolean);
    if (step.purpose === "databases") {
      databases.push(...values);
    } else if (step.purpose === "schemas") {
      schemas.push(...values);
    }
  }
  return { databases, schemas };
}

/**
 * Discovers schemas for one or more selected databases independently (PostgreSQL multi-DB safe).
 */
export async function discoverSchemasForDatabases(
  ws: WorkspaceMapping,
  databases: string[],
): Promise<{ schemasByDb: Record<string, string[]>; errorsByDb: Record<string, string> }> {
  const schemasByDb: Record<string, string[]> = {};
  const errorsByDb: Record<string, string> = {};
  for (const db of databases) {
    try {
      const plan = await invoke<{ steps: QueryStep[] }>("dbsync/plan/discovery", {
        workspaceId: ws.id,
        database: db,
      });
      const schemaStep = plan.steps.find((s) => s.purpose === "schemas");
      if (!schemaStep) {
        schemasByDb[db] = [];
        continue;
      }
      const { payload: res } = await runQueryStep(ws.connectionId, schemaStep);
      schemasByDb[db] = res.rows.map((r) => String(r[0] ?? "")).filter(Boolean);
    } catch (e) {
      errorsByDb[db] = String(e);
      schemasByDb[db] = [];
    }
  }
  return { schemasByDb, errorsByDb };
}

const MAX_PAGES = 200; // Safety cap: up to 1,000,000 rows @ 5000/page (or 100,000 routines @ 500/page)
const PAGE_SIZE = 5000;
const MAX_CHUNK_BYTES = 180_000; // Always stay well below DBX plugin bridge request limit (~1-8 MiB)

function chunkRowsByBytes(rows: unknown[][], maxBytes = MAX_CHUNK_BYTES): unknown[][][] {
  const chunks: unknown[][][] = [];
  let cur: unknown[][] = [];
  let curBytes = 0;
  for (const row of rows) {
    const est = JSON.stringify(row).length + 2;
    if (cur.length > 0 && curBytes + est > maxBytes) {
      chunks.push(cur);
      cur = [];
      curBytes = 0;
    }
    cur.push(row);
    curBytes += est;
  }
  if (cur.length > 0) chunks.push(cur);
  return chunks;
}

async function runQueryStepPaginated(
  connectionId: string,
  dialect: "postgres" | "oracle",
  step: QueryStep,
  timeoutMs: number,
  onPage?: (page: number, rowCount: number, truncated: boolean, elapsedMs: number) => void,
): Promise<QueryResultPayload> {
  const pageSize = Math.max(1, Math.min(PAGE_SIZE, step.maxRows || PAGE_SIZE));
  const baseSQL = step.sql.replace(/;\s*$/, "");
  const canPaginate = /ORDER\s+BY/i.test(baseSQL);
  const hasExplicitLimit = /\bLIMIT\s+\d+/i.test(baseSQL);

  // Enforce LIMIT pageSize on page 1 for PostgreSQL so expensive expressions (e.g. pg_get_functiondef)
  // are never evaluated across thousands of rows that the host will immediately truncate.
  const firstStep: QueryStep =
    dialect === "postgres" && canPaginate && !hasExplicitLimit
      ? { ...step, sql: `${baseSQL}\nLIMIT ${pageSize}`, maxRows: pageSize }
      : { ...step, maxRows: pageSize };

  const first = await runQueryStep(connectionId, firstStep, timeoutMs);
  const firstMaybeMore = Boolean(first.payload.truncated) || first.payload.rows.length >= pageSize;
  onPage?.(1, first.payload.rows.length, firstMaybeMore, first.elapsedMs);

  // Paginate whenever the host signals truncated OR returned a full pageSize page.
  if (!firstMaybeMore || !canPaginate || first.payload.rows.length === 0) {
    return first.payload;
  }

  const allRows = [...first.payload.rows];
  // CRITICAL: Advance offset by ACTUAL rows received (not fixed pageSize) because DBX host.data:read
  // may truncate a response by byte size (e.g. returning 977 rows instead of 5000).
  let offset = first.payload.rows.length;
  let truncated = true;
  for (let page = 2; page <= MAX_PAGES; page++) {
    // Use ROWNUM wrapper for Oracle so pagination works on both 11g and 12c+.
    const pagedSQL =
      dialect === "oracle"
        ? `SELECT * FROM (SELECT dbx_inner_.*, ROWNUM AS dbx_rn_ FROM (${baseSQL}) dbx_inner_ WHERE ROWNUM <= ${offset + pageSize}) WHERE dbx_rn_ > ${offset}`
        : `${baseSQL}\nLIMIT ${pageSize} OFFSET ${offset}`;
    const pagedStep: QueryStep = {
      ...step,
      sql: pagedSQL,
      maxRows: pageSize,
    };
    const next = await runQueryStep(connectionId, pagedStep, timeoutMs);
    const maybeMore = Boolean(next.payload.truncated) || next.payload.rows.length >= pageSize;
    onPage?.(page, next.payload.rows.length, maybeMore, next.elapsedMs);
    if (next.payload.rows.length === 0) {
      truncated = false;
      break;
    }
    allRows.push(...next.payload.rows);
    offset += next.payload.rows.length;
    if (!maybeMore) {
      truncated = false;
      break;
    }
  }
  return {
    stepId: step.id,
    columns: first.payload.columns,
    rows: allRows,
    truncated,
  };
}

async function streamTableChunks(
  workspaceId: string,
  database: string,
  payload: QueryResultPayload,
  onChunk?: (done: number, total: number) => void,
): Promise<void> {
  const chunks = chunkRowsByBytes(payload.rows, MAX_CHUNK_BYTES);
  let done = 0;
  for (const slice of chunks) {
    await invoke(
      "dbsync/tables/push",
      {
        workspaceId,
        database,
        result: {
          stepId: payload.stepId,
          columns: payload.columns,
          rows: slice,
          truncated: payload.truncated,
        },
      },
      60000,
    );
    done += slice.length;
    onChunk?.(done, payload.rows.length);
  }
}

async function streamBufferedPayload(
  workspaceId: string,
  database: string,
  payload: QueryResultPayload,
  origin: "external" | "realtime",
  opts?: {
    skipIndexRebuild?: boolean;
    skipStateSave?: boolean;
    onChunk?: (done: number, total: number) => void;
  },
): Promise<SyncReport> {
  const total = payload.rows.length;
  if (total === 0) {
    return { workspaceId, added: [], updated: [], deleted: [], unchanged: 0, durationMs: 0 };
  }
  await invoke("dbsync/stream/begin", { workspaceId, database }, 30000);
  const chunks = chunkRowsByBytes(payload.rows, MAX_CHUNK_BYTES);
  let done = 0;
  for (const slice of chunks) {
    await invoke(
      "dbsync/stream/push",
      {
        workspaceId,
        database,
        result: {
          stepId: payload.stepId,
          columns: payload.columns,
          rows: slice,
          truncated: payload.truncated,
        },
      },
      60000,
    );
    done += slice.length;
    opts?.onChunk?.(done, total);
  }
  return invoke<SyncReport>(
    "dbsync/stream/flush",
    {
      workspaceId,
      database,
      origin,
      skipIndexRebuild: opts?.skipIndexRebuild ?? true,
      skipStateSave: opts?.skipStateSave ?? true,
    },
    120000,
  );
}

const MULTI_ROW_OBJECT_STEPS = new Set(["ora_all_source", "ora_indexes"]);

async function applyPayloadChunked(
  workspaceId: string,
  database: string,
  payload: QueryResultPayload,
  onChunk: (done: number, total: number, rep: SyncReport) => void,
): Promise<SyncReport> {
  const agg: SyncReport = {
    workspaceId,
    added: [],
    updated: [],
    deleted: [],
    unchanged: 0,
    durationMs: 0,
  };
  const total = payload.rows.length;
  if (total === 0) return agg;

  // Byte-size-aware chunking guarantees every bridge RPC stays well under DBX's limit.
  const chunks = chunkRowsByBytes(payload.rows, MAX_CHUNK_BYTES);
  let done = 0;
  for (const slice of chunks) {
    const rep = await invoke<SyncReport>(
      "dbsync/apply/snapshot",
      {
        workspaceId,
        database,
        origin: "external",
        results: [
          {
            stepId: payload.stepId,
            columns: payload.columns,
            rows: slice,
            truncated: payload.truncated,
          },
        ],
        isFullReconcile: false,
        skipIndexRebuild: true,
        skipStateSave: true,
      },
      120000,
    );
    agg.added.push(...rep.added);
    agg.updated.push(...rep.updated);
    agg.deleted.push(...rep.deleted);
    absorbIssues(agg, rep);
    agg.unchanged += rep.unchanged;
    agg.durationMs += rep.durationMs;
    done += slice.length;
    onChunk(done, total, rep);
  }
  return agg;
}

async function streamFingerprintChunks(
  workspaceId: string,
  database: string,
  payload: QueryResultPayload,
  onChunk?: (done: number, total: number) => void,
): Promise<void> {
  const chunks = chunkRowsByBytes(payload.rows, MAX_CHUNK_BYTES);
  let done = 0;
  for (const slice of chunks) {
    await invoke(
      "dbsync/fp/push",
      {
        workspaceId,
        database,
        result: {
          stepId: payload.stepId,
          columns: payload.columns,
          rows: slice,
          truncated: payload.truncated,
        },
      },
      60000,
    );
    done += slice.length;
    onChunk?.(done, payload.rows.length);
  }
}

async function runCatalogSteps(
  ws: WorkspaceMapping,
  db: string,
  scopeLabel: string,
  steps: QueryStep[],
  totalReport: SyncReport,
  progress: (msg: string, pct?: number) => void,
  emit: (entry: Omit<SyncLogEntry, "id" | "ts">) => void,
  checkCancel: () => void,
  basePct = 50,
  spanPct = 45,
): Promise<{ allComplete: boolean }> {
  const tableStepIDs = new Set([
    "pg_columns",
    "pg_constraints",
    "pg_table_comments",
    "ora_columns",
    "ora_constraints",
    "ora_table_comments",
  ]);
  let allComplete = true;

  // Partition steps into sequential table triplets vs independent non-table steps
  // so non-table DB queries can execute up to 3 concurrently while sidecar applies stay serialized.
  const tableTriplets: QueryStep[][] = [];
  const otherSteps: QueryStep[] = [];
  let curTriplet: QueryStep[] = [];
  for (const step of steps) {
    if (tableStepIDs.has(step.id)) {
      if ((step.id === "pg_columns" || step.id === "ora_columns") && curTriplet.length > 0) {
        tableTriplets.push(curTriplet);
        curTriplet = [];
      }
      curTriplet.push(step);
    } else {
      if (curTriplet.length > 0) {
        tableTriplets.push(curTriplet);
        curTriplet = [];
      }
      otherSteps.push(step);
    }
  }
  if (curTriplet.length > 0) tableTriplets.push(curTriplet);

  const totalSteps = Math.max(1, steps.length);
  let completedSteps = 0;
  const reportStepPct = (msg: string) => {
    const pct = Math.min(98, Math.round(basePct + (completedSteps / totalSteps) * spanPct));
    progress(msg, pct);
  };

  // 1. Run table triplets sequentially (columns -> constraints -> comments -> flush)
  for (const triplet of tableTriplets) {
    checkCancel();
    await invoke("dbsync/tables/begin", { workspaceId: ws.id, database: db });
    for (const step of triplet) {
      checkCancel();
      const stepScope = `${scopeLabel} · ${step.id}`;
      reportStepPct(`[${scopeLabel}] ${step.purpose} (${completedSteps + 1}/${totalSteps})…`);
      emit({
        level: "step",
        scope: stepScope,
        message: `Executing ${step.purpose} query (${completedSteps + 1}/${totalSteps})…`,
      });
      let payload: QueryResultPayload;
      try {
        payload = await runQueryStepPaginated(
          ws.connectionId,
          ws.dialect,
          step,
          60000,
          (page, count, trunc, ms) => {
            emit({
              level: trunc && page === MAX_PAGES ? "warn" : "ok",
              scope: page > 1 ? `${stepScope} p${page}` : stepScope,
              message: `${count} row(s)${trunc ? (page === MAX_PAGES ? " — TRUNCATED (max pages reached)" : " — fetching next page…") : ""}`,
              elapsedMs: ms,
            });
          },
        );
      } catch (e) {
        emit({ level: "err", scope: stepScope, message: `Query failed/timed out: ${e}` });
        throw new Error(`[${stepScope}] ${e}`);
      }
      if (payload.truncated) allComplete = false;
      if (payload.rows.length > 0) {
        reportStepPct(`[${scopeLabel}] Streaming ${step.purpose} (${payload.rows.length} rows)…`);
        await streamTableChunks(ws.id, db, payload, (done, tot) => {
          reportStepPct(`[${scopeLabel}] Streaming ${step.purpose} (${done}/${tot})…`);
        });
        emit({
          level: "info",
          scope: stepScope,
          message: `Buffered ${payload.rows.length} ${step.purpose} row(s) in sidecar`,
        });
      }
      completedSteps++;
    }
    reportStepPct(`[${scopeLabel}] Building & writing tables…`);
    emit({
      level: "step",
      scope: `${scopeLabel} · tables`,
      message: "Assembling CREATE TABLE DDL & writing files…",
    });
    const rep = await invoke<SyncReport>(
      "dbsync/tables/flush",
      { workspaceId: ws.id, database: db, origin: "external", skipStateSave: true },
      120000,
    );
    totalReport.added.push(...rep.added);
    totalReport.updated.push(...rep.updated);
    absorbIssues(totalReport, rep);
    totalReport.unchanged += rep.unchanged;
    emit({
      level: "ok",
      scope: `${scopeLabel} · tables`,
      message: `Applied: +${rep.added.length} added, ~${rep.updated.length} updated, ${rep.unchanged} unchanged`,
      elapsedMs: rep.durationMs,
    });
  }

  // 2. Run independent non-table steps with bounded DB query concurrency (3 for PG, 2 for Oracle)
  // while serializing sidecar applySnapshot writes via a promise chain (pipelining DB fetch + disk write).
  if (otherSteps.length > 0) {
    const queryConcurrency = ws.dialect === "postgres" ? 3 : 2;
    let applyChain: Promise<void> = Promise.resolve();

    await runWithConcurrency(otherSteps, queryConcurrency, async (step) => {
      checkCancel();
      const stepScope = `${scopeLabel} · ${step.id}`;
      reportStepPct(`[${scopeLabel}] Fetching ${step.purpose}…`);
      emit({
        level: "step",
        scope: stepScope,
        message: `Executing ${step.purpose} query…`,
      });
      let payload: QueryResultPayload;
      try {
        payload = await runQueryStepPaginated(
          ws.connectionId,
          ws.dialect,
          step,
          60000,
          (page, count, trunc, ms) => {
            emit({
              level: trunc && page === MAX_PAGES ? "warn" : "ok",
              scope: page > 1 ? `${stepScope} p${page}` : stepScope,
              message: `${count} row(s)${trunc ? (page === MAX_PAGES ? " — TRUNCATED (max pages reached)" : " — fetching next page…") : ""}`,
              elapsedMs: ms,
            });
          },
        );
      } catch (e) {
        emit({ level: "err", scope: stepScope, message: `Query failed/timed out: ${e}` });
        throw new Error(`[${stepScope}] ${e}`);
      }
      if (payload.truncated) allComplete = false;

      // Pipeline: enqueue sidecar apply while other workers continue fetching DB queries.
      const myApply = applyChain.then(async () => {
        checkCancel();
        if (payload.rows.length > 0) {
          reportStepPct(`[${scopeLabel}] Writing ${step.purpose} (${payload.rows.length} rows)…`);
          const rep = MULTI_ROW_OBJECT_STEPS.has(step.id)
            ? await streamBufferedPayload(ws.id, db, payload, "external", {
                skipIndexRebuild: true,
                skipStateSave: true,
                onChunk: (done, tot) => {
                  reportStepPct(`[${scopeLabel}] Streaming ${step.purpose} (${done}/${tot})…`);
                },
              })
            : await applyPayloadChunked(ws.id, db, payload, (done, tot) => {
                reportStepPct(`[${scopeLabel}] Writing ${step.purpose} (${done}/${tot})…`);
              });
          totalReport.added.push(...rep.added);
          totalReport.updated.push(...rep.updated);
          absorbIssues(totalReport, rep);
          totalReport.unchanged += rep.unchanged;
          emit({
            level: "ok",
            scope: `${scopeLabel} · apply:${step.purpose}`,
            message: `Applied: +${rep.added.length} added, ~${rep.updated.length} updated, ${rep.unchanged} unchanged`,
            elapsedMs: rep.durationMs,
          });
        }
        completedSteps++;
        reportStepPct(`[${scopeLabel}] Synced ${step.purpose}`);
      });
      applyChain = myApply.catch(() => {});
      await myApply;
    });
  }

  return { allComplete };
}

/**
 * Runs a fast incremental sync via DBX Host API using server-side fingerprinting
 * (Oracle ALL_OBJECTS.LAST_DDL_TIME and PostgreSQL per-type MD5 hashes).
 * Zero raw DB passwords required; safe-deletes only when fingerprints complete cleanly.
 */
export async function runHostSync(
  ws: WorkspaceMapping,
  cfg: TeamConfig,
  opts?: SyncRunOptions | ((msg: string) => void),
): Promise<SyncReport> {
  const options: SyncRunOptions = typeof opts === "function" ? { onProgress: opts } : opts || {};
  const emit = (entry: Omit<SyncLogEntry, "id" | "ts">) => options.onLog?.(entry);
  const progress = (msg: string, pct?: number) => options.onProgress?.(msg, pct);
  const checkCancel = () => {
    if (options.isCancelled?.()) {
      emit({ level: "warn", scope: ws.name, message: "Sync cancelled by user." });
      throw new Error("Sync cancelled by user.");
    }
  };

  const targetDbs =
    cfg.dialect === "postgres" && cfg.databases && cfg.databases.length > 0
      ? cfg.databases
      : [ws.defaultDatabase || ""];

  emit({
    level: "info",
    scope: ws.name,
    message: `Starting ${cfg.dialect} sync for ${targetDbs.length} DB(s): ${targetDbs.map((d) => d || "(default)").join(", ")}`,
  });

  const totalReport: SyncReport = {
    workspaceId: ws.id,
    added: [],
    updated: [],
    deleted: [],
    unchanged: 0,
    durationMs: 0,
  };
  const t0 = performance.now();

  for (let dbIdx = 0; dbIdx < targetDbs.length; dbIdx++) {
    const db = targetDbs[dbIdx];
    checkCancel();
    const dbLabel = db || "(default)";
    const dbBasePct = Math.round((dbIdx / targetDbs.length) * 100);
    const dbSpanPct = Math.round(100 / targetDbs.length);
    progress(`Discovering schemas in ${dbLabel}…`, dbBasePct + 2);
    emit({ level: "step", scope: dbLabel, message: "Discovering schemas…" });

    let activeSchemas: string[] = [];
    try {
      activeSchemas = await discoverSchemasOnly(ws, db);
      emit({
        level: "ok",
        scope: dbLabel,
        message: `Found ${activeSchemas.length} schema(s) on server`,
      });
    } catch (e) {
      emit({
        level: "err",
        scope: dbLabel,
        message: `Schema discovery failed: ${e}`,
      });
      throw new Error(`[${dbLabel} / schemas] ${e}`);
    }

    const fpPlan = await invoke<{ step: QueryStep | null; steps?: QueryStep[]; schemas: string[] }>(
      "dbsync/plan/fingerprints",
      { workspaceId: ws.id, database: db, schemas: activeSchemas },
    );
    const filteredSchemas = fpPlan.schemas || activeSchemas;
    const fpSteps = fpPlan.steps?.length ? fpPlan.steps : fpPlan.step ? [fpPlan.step] : [];
    emit({
      level: "info",
      scope: dbLabel,
      message: `Filtered target schemas (${filteredSchemas.length}): ${filteredSchemas.join(", ") || "(none)"}`,
    });

    // Begin chunked apply & fingerprint session for this DB.
    await invoke("dbsync/apply/begin", { workspaceId: ws.id, database: db });
    let dbAllComplete = true;
    let dbFinalized = false;

    try {
      let useFullCatalog = fpSteps.length === 0;
      let ranFingerprint = false;

      if (fpSteps.length > 0) {
        ranFingerprint = true;
        await invoke("dbsync/fp/begin", { workspaceId: ws.id, database: db });
        let fpComplete = true;
        let totalFpRows = 0;
        let fpDone = 0;
        const fpConcurrency = cfg.dialect === "postgres" ? 3 : 1;

        await runWithConcurrency(fpSteps, fpConcurrency, async (step, i) => {
          checkCancel();
          const stepScope = `${dbLabel} · ${step.id}`;
          progress(
            `[${dbLabel}] Fingerprinting ${step.purpose} (${fpDone + 1}/${fpSteps.length})…`,
            dbBasePct + Math.round((fpDone / Math.max(1, fpSteps.length)) * dbSpanPct * 0.45),
          );
          emit({
            level: "step",
            scope: stepScope,
            message: `Checking ${step.purpose} (${i + 1}/${fpSteps.length})…`,
          });
          try {
            const payload = await runQueryStepPaginated(
              ws.connectionId,
              ws.dialect,
              step,
              60000,
              (page, count, trunc, ms) => {
                emit({
                  level: trunc && page === MAX_PAGES ? "warn" : "ok",
                  scope: page > 1 ? `${stepScope} p${page}` : stepScope,
                  message: `${count} fingerprint(s)${trunc ? (page === MAX_PAGES ? " — TRUNCATED" : " — next page…") : ""}`,
                  elapsedMs: ms,
                });
              },
            );
            if (payload.truncated) fpComplete = false;
            totalFpRows += payload.rows.length;
            if (payload.rows.length > 0) {
              await streamFingerprintChunks(ws.id, db, payload);
            }
            fpDone++;
            progress(
              `[${dbLabel}] Fingerprinted ${fpDone}/${fpSteps.length} types`,
              dbBasePct + Math.round((fpDone / Math.max(1, fpSteps.length)) * dbSpanPct * 0.45),
            );
          } catch (e) {
            emit({ level: "err", scope: stepScope, message: String(e) });
            throw new Error(`[${stepScope}] ${e}`);
          }
        });

        if (!fpComplete) dbAllComplete = false;

        const diffRes = await invoke<{
          changedCount: number;
          totalCount: number;
          useFullCatalog: boolean;
          steps: QueryStep[];
        }>(
          "dbsync/fp/diff",
          {
            workspaceId: ws.id,
            database: db,
            schemas: filteredSchemas,
            complete: fpComplete,
          },
          60000,
        );

        emit({
          level: "info",
          scope: `${dbLabel} · diff`,
          message: `Scanned ${diffRes.totalCount || totalFpRows} fingerprint(s): ${diffRes.changedCount} new/changed${diffRes.useFullCatalog ? " (using fast batched catalog fetch)" : ""}`,
        });

        if (diffRes.changedCount === 0) {
          totalReport.unchanged += diffRes.totalCount || totalFpRows;
        } else if (diffRes.useFullCatalog) {
          useFullCatalog = true;
        } else if (diffRes.steps?.length > 0) {
          totalReport.unchanged += Math.max(0, (diffRes.totalCount || totalFpRows) - diffRes.changedCount);
          const res = await runCatalogSteps(
            ws,
            db,
            `${dbLabel} (delta)`,
            diffRes.steps,
            totalReport,
            progress,
            emit,
            checkCancel,
            dbBasePct + Math.round(dbSpanPct * 0.5),
            Math.round(dbSpanPct * 0.45),
          );
          if (!res.allComplete) dbAllComplete = false;
        }
      }

      if (useFullCatalog) {
        // For PostgreSQL with multiple schemas, query per-schema to avoid timeouts & 5000-row truncation.
        const schemaBatches: string[][] =
          cfg.dialect === "postgres" && filteredSchemas.length > 1
            ? filteredSchemas.map((s) => [s])
            : [filteredSchemas];

        for (let bi = 0; bi < schemaBatches.length; bi++) {
          const batch = schemaBatches[bi];
          if (batch.length === 0) continue;
          const scopeLabel = batch.length === 1 ? `${dbLabel}.${batch[0]}` : dbLabel;
          const catPlan = await invoke<{ steps: QueryStep[]; changedCount: number }>(
            "dbsync/plan/catalog",
            {
              workspaceId: ws.id,
              database: db,
              schemas: batch,
            },
          );
          const res = await runCatalogSteps(
            ws,
            db,
            scopeLabel,
            catPlan.steps || [],
            totalReport,
            progress,
            emit,
            checkCancel,
            dbBasePct + Math.round((bi / Math.max(1, schemaBatches.length)) * dbSpanPct * 0.9),
            Math.round((dbSpanPct * 0.9) / Math.max(1, schemaBatches.length)),
          );
          if (!res.allComplete) dbAllComplete = false;
        }
      } else if (!ranFingerprint) {
        dbAllComplete = false;
      }

      // Finalize DB session (Safe Delete Guard + save state once + rebuild fuzzy index once).
      progress(`[${dbLabel}] Finalizing & updating index…`, Math.min(99, dbBasePct + dbSpanPct - 2));
      const fin = await invoke<SyncReport>(
        "dbsync/apply/finalize",
        {
          workspaceId: ws.id,
          database: db,
          origin: "external",
          complete: dbAllComplete,
        },
        120000,
      );
      dbFinalized = true;
      totalReport.deleted.push(...fin.deleted);
      absorbIssues(totalReport, fin);
      if (fin.pendingDelete) {
        totalReport.pendingDeletes = [...(totalReport.pendingDeletes || []), fin.pendingDelete];
      }
      totalReport.skippedDelete = totalReport.skippedDelete || fin.skippedDelete;
      emit({
        level: fin.skippedDelete ? "warn" : "ok",
        scope: `${dbLabel} · finalize`,
        message: fin.pendingDelete
          ? `${fin.pendingDelete.count} of ${fin.pendingDelete.tracked} object(s) not found in the DB — nothing deleted, waiting for confirmation: ${fin.pendingDelete.sample.slice(0, 5).join(", ")}${fin.pendingDelete.count > 5 ? "…" : ""}`
          : fin.skippedDelete
          ? "Finished (Safe Delete Guard skipped deletions — incremental or truncated)."
          : `Reconciled: -${fin.deleted.length} deleted`,
        elapsedMs: fin.durationMs,
      });
      if (fin.renamed) {
        emit({
          level: "info",
          scope: `${dbLabel} · finalize`,
          message: `Renamed ${fin.renamed} trigger file(s) to <table>__<trigger>.sql (one-time change in v0.1.30)`,
        });
      }
    } finally {
      if (!dbFinalized) {
        await invoke(
          "dbsync/apply/finalize",
          {
            workspaceId: ws.id,
            database: db,
            complete: false,
          },
          60000,
        ).catch(() => {});
      }
    }
  }

  totalReport.durationMs = Math.round(performance.now() - t0);
  emit({
    level: "ok",
    scope: ws.name,
    message: `Done! +${totalReport.added.length} ~${totalReport.updated.length} -${totalReport.deleted.length} (${totalReport.unchanged} unchanged)`,
    elapsedMs: totalReport.durationMs,
  });
  return totalReport;
}

/**
 * Handles debounced realtime DDL observation events using fast targeted fetch & verified single-object DROP.
 */
export async function runTargetedSync(
  ws: WorkspaceMapping,
  events: PendingDDLEvent[],
  cfg: TeamConfig,
  onProgress?: (msg: string) => void,
): Promise<SyncReport> {
  const needsFull = events.some((e) => e.parsed.needsSchemaReconcile);
  if (needsFull) {
    return runHostSync(ws, cfg, onProgress);
  }
  const merged: SyncReport = {
    workspaceId: ws.id,
    added: [],
    updated: [],
    deleted: [],
    unchanged: 0,
    durationMs: 0,
  };
  for (const ev of events) {
    const db =
      cfg.dialect === "oracle"
        ? ws.defaultDatabase || ""
        : ev.database || ws.defaultDatabase || "";
    if (ev.parsed.action === "DROP") {
      const verify = await invoke<{ step: QueryStep | null }>("dbsync/plan/verifyDrop", {
        workspaceId: ws.id,
        database: db,
        parsed: ev.parsed,
      });
      if (!verify.step) {
        return runHostSync(ws, cfg, onProgress);
      }
      onProgress?.(`Verifying drop of ${ev.parsed.schema || ""}.${ev.parsed.name || ""}…`);
      const { payload } = await runQueryStep(ws.connectionId, verify.step, 30000);
      if (payload.rows.length === 0) {
        const rep = await invoke<SyncReport>("dbsync/apply/dropIfMissing", {
          workspaceId: ws.id,
          database: db,
          origin: "realtime",
          parsed: ev.parsed,
        });
        merged.deleted.push(...rep.deleted);
      }
      continue;
    }

    const plan = await invoke<{ steps: QueryStep[] }>("dbsync/plan/targeted", {
      workspaceId: ws.id,
      database: db,
      parsed: ev.parsed,
    });
    if (!plan.steps.length) continue;
    onProgress?.(`Syncing ${ev.parsed.schema || ""}.${ev.parsed.name || ""}…`);
    const results: QueryResultPayload[] = [];
    for (const step of plan.steps) {
      const payload = await runQueryStepPaginated(ws.connectionId, ws.dialect, step, 60000);
      results.push(payload);
    }
    const singleMultiRow = results.length === 1 && MULTI_ROW_OBJECT_STEPS.has(results[0].stepId);
    const rep = singleMultiRow
      ? await streamBufferedPayload(ws.id, db, results[0], "realtime", {
          skipIndexRebuild: false,
          skipStateSave: false,
        })
      : await invoke<SyncReport>("dbsync/apply/snapshot", {
          workspaceId: ws.id,
          database: db,
          origin: "realtime",
          results,
          isFullReconcile: false,
        });
    merged.added.push(...rep.added);
    merged.updated.push(...rep.updated);
    merged.deleted.push(...rep.deleted);
    absorbIssues(merged, rep);
    merged.unchanged += rep.unchanged;
    merged.durationMs += rep.durationMs;
  }
  return merged;
}

/**
 * Optional DBX host.ai commit message summarizer.
 */
export async function summarizeCommitWithAI(diffText: string, fileList: string[]): Promise<string> {
  const ai = window.dbxPlugin?.ai;
  if (!window.dbxPlugin?.capabilities?.aiCompletion || !ai?.listModels || !ai?.generateText) {
    throw new Error("DBX AI text completion is not available on this host.");
  }
  const models: DbxAiModel[] = await ai.listModels();
  if (!models.length) {
    throw new Error("No API AI model configured in DBX Settings.");
  }
  const picked = models.find((m) => m.isDefault) || models[0];
  const prompt = [
    "Write a single concise Conventional Commit message (e.g. 'feat(db): update procedure hr.sp_calc') for these database DDL changes.",
    "Return ONLY the commit message line (max 72 chars), no quotes, no markdown.",
    "",
    "Changed files:",
    fileList.slice(0, 30).join("\n"),
    "",
    "Diff excerpt:",
    diffText.slice(0, 6000),
  ].join("\n");
  const res = await ai.generateText({
    configId: picked.configId,
    model: picked.model,
    prompt,
  });
  return res.text.trim().replace(/^["'`]|["'`]$/g, "");
}
