<script lang="ts">
  import ConfirmDialog from "./lib/ConfirmDialog.svelte";
  import DeployModal from "./lib/DeployModal.svelte";
  import DiffViewer from "./lib/DiffViewer.svelte";
  import FuzzyFinder from "./lib/FuzzyFinder.svelte";
  import Icon from "./lib/Icon.svelte";
  import SettingsModal from "./lib/SettingsModal.svelte";
  import WorkspacePicker from "./lib/WorkspacePicker.svelte";
  import {
    chunkPathsByBytes,
    invoke,
    listConnections,
    confirmPendingDelete,
    runHostSync,
    runTargetedSync,
    summarizeCommitWithAI,
    type BranchGuardState,
    type BranchInfo,
    type FileChange,
    type GitStatusResponse,
    type LockfileSummary,
    type PendingDDLEvent,
    type PendingDelete,
    type RepoStatus,
    type SyncLogEntry,
    type SyncReport,
    type TeamConfig,
    type WorkspaceMapping,
  } from "./lib/api";
  import type { DbxCapabilities, DbxConnectionSummary } from "./lib/dbx";
  import { parseObjectPath } from "./lib/pathUtils";

  let ready = $state(false);
  let capabilities = $state<DbxCapabilities>({});
  let connections = $state<DbxConnectionSummary[]>([]);
  let workspaces = $state<WorkspaceMapping[]>([]);
  let activeWorkspaceId = $state("");
  let teamConfig = $state<TeamConfig | null>(null);

  // Per-workspace in-memory cache so switching workspaces feels instant (0ms).
  interface WorkspaceCacheEntry {
    repoStatus: RepoStatus;
    branchGuard: BranchGuardState | null;
    teamConfig: TeamConfig | null;
    lastSyncedLabel: string;
    stateObjectCount: number;
    lockfileInfo: { enabled: boolean; exists: boolean; objectCount: number } | null;
  }
  const workspaceCache = new Map<string, WorkspaceCacheEntry>();

  // Sync status & opt-in log drawer
  let syncing = $state(false);
  let syncCancelRequested = $state(false);
  let syncProgress = $state("");
  let syncPercent = $state(0);
  let lastSyncedLabel = $state("Never synced");
  let stateObjectCount = $state(0);
  let lockfileInfo = $state<{ enabled: boolean; exists: boolean; objectCount: number } | null>(null);
  let dismissedLockBannerWs = $state<Record<string, boolean>>({});
  let lockGenerating = $state(false);
  let toastMsg = $state("");
  let toastKind = $state<"ok" | "err" | "warn">("ok");
  let logOpen = $state(false);
  let logEntries = $state<SyncLogEntry[]>([]);
  let logSeq = 1;
  let logContainer = $state<HTMLDivElement | null>(null);
  let realtimeQueue: PendingDDLEvent[] = [];
  const seenHostObsIds = new Set<number>();
  let realtimeActive = $derived(Boolean(capabilities.observations));

  // Resizable left pane (persisted)
  let leftPaneWidth = $state(readStoredNumber("dbsync.leftPaneWidth", 380, 270, 640));
  let resizing = $state(false);

  // View mode: flat vs grouped by schema/type (persisted)
  let viewMode = $state<"flat" | "grouped">(readStoredViewMode());
  let collapsedGroups = $state<Record<string, boolean>>({});
  let externalExpanded = $state(true);
  let userToggledExternal = $state(false);

  function readStoredNumber(key: string, fallback: number, min: number, max: number): number {
    try {
      const raw = localStorage.getItem(key);
      if (!raw) return fallback;
      const n = Number(raw);
      return Number.isFinite(n) ? Math.max(min, Math.min(max, n)) : fallback;
    } catch {
      return fallback;
    }
  }

  function readStoredViewMode(): "flat" | "grouped" {
    try {
      return localStorage.getItem("dbsync.viewMode") === "grouped" ? "grouped" : "flat";
    } catch {
      return "flat";
    }
  }

  function setViewMode(next: "flat" | "grouped") {
    viewMode = next;
    try {
      localStorage.setItem("dbsync.viewMode", next);
    } catch {}
  }

  function startResize(e: MouseEvent) {
    e.preventDefault();
    resizing = true;
    const startX = e.clientX;
    const startW = leftPaneWidth;
    function onMove(ev: MouseEvent) {
      leftPaneWidth = Math.max(270, Math.min(640, startW + (ev.clientX - startX)));
    }
    function onUp() {
      resizing = false;
      window.removeEventListener("mousemove", onMove);
      window.removeEventListener("mouseup", onUp);
      try {
        localStorage.setItem("dbsync.leftPaneWidth", String(leftPaneWidth));
      } catch {}
    }
    window.addEventListener("mousemove", onMove);
    window.addEventListener("mouseup", onUp);
  }

  function appendLog(entry: Omit<SyncLogEntry, "id" | "ts">) {
    const now = new Date();
    const ts = `${now.toTimeString().slice(0, 8)}.${String(now.getMilliseconds()).padStart(3, "0")}`;
    logEntries = [...logEntries.slice(-299), { id: logSeq++, ts, ...entry }];
    queueMicrotask(() => {
      if (logContainer) logContainer.scrollTop = logContainer.scrollHeight;
    });
  }

  async function copyText(text: string, toastLabel?: string) {
    try {
      const api = window.dbxPlugin as unknown as { copy?: (t: string) => Promise<void> };
      if (api?.copy) await api.copy(text);
      else await navigator.clipboard.writeText(text);
      if (toastLabel) showToast(toastLabel);
    } catch (e) {
      showToast(`Copy failed: ${e}`, "err");
    }
  }

  async function copyLogs() {
    const text = logEntries
      .map(
        (l) =>
          `[${l.ts}] [${l.level.toUpperCase()}] [${l.scope}] ${l.message}${l.elapsedMs != null ? ` (${l.elapsedMs}ms)` : ""}`,
      )
      .join("\n");
    await copyText(text, "Copied sync log to clipboard");
  }

  // Git state
  let repoStatus = $state<RepoStatus>({
    isRepo: false,
    branch: "",
    ahead: 0,
    behind: 0,
    staged: [],
    unstaged: [],
    hasRemote: false,
  });
  let branchGuard = $state<BranchGuardState | null>(null);
  let commitMessage = $state("");
  let userEditedCommit = $state(false);
  let changeFilter = $state("");
  let filterInputEl = $state<HTMLInputElement | null>(null);
  let gitBusy = $state(false);
  let gitBusyLabel = $state("");
  let pendingOptimisticCount = $state(0);

  // Virtual scroll + keyboard cursor + multi-select
  let changesScrollEl = $state<HTMLDivElement | null>(null);
  let changesScrollTop = $state(0);
  let changesViewportH = $state(420);
  let cursorKey = $state("");
  let selectedKeys = $state<Record<string, boolean>>({});
  let lastClickedKey = $state("");

  // Workspace picker & branch popover
  let wsPickerOpen = $state(false);
  let branchMenuOpen = $state(false);
  let branches = $state<BranchInfo>({ current: "", local: [], remote: [] });
  let branchFilter = $state("");
  let newBranchName = $state("");

  // Viewer (lazy diff or file preview) + race-condition guard
  let viewerPath = $state("");
  let viewerMode = $state<"diff" | "file">("diff");
  let viewerStaged = $state(false);
  let viewerContent = $state("");
  let viewerLoading = $state(false);
  let diffReqSeq = 0;
  let diffDebounceTimer: ReturnType<typeof setTimeout> | undefined;

  // Modals
  let fuzzyOpen = $state(false);
  let deployOpen = $state(false);
  let settingsOpen = $state(false);
  let editingWorkspace = $state<WorkspaceMapping | null>(null);
  let confirmState = $state<{
    open: boolean;
    title: string;
    message: string;
    confirmLabel: string;
    danger: boolean;
    action: (() => void) | null;
  }>({
    open: false,
    title: "",
    message: "",
    confirmLabel: "Confirm",
    danger: false,
    action: null,
  });

  const activeWorkspace = $derived(
    workspaces.find((w) => w.id === activeWorkspaceId) || null,
  );

  type ChangeRow =
    | { kind: "header"; key: string; section: "staged" | "mine" | "external"; count: number }
    | { kind: "subgroup"; key: string; section: "staged" | "mine" | "external"; label: string; paths: string[]; collapsed: boolean }
    | { kind: "file"; key: string; section: "staged" | "mine" | "external"; change: FileChange }
    | { kind: "empty"; key: string; text: string };

  const ROW_H = 30;
  const OVERSCAN = 14;

  const filteredStaged = $derived.by(() => {
    const q = changeFilter.trim().toLowerCase();
    return !q ? repoStatus.staged : repoStatus.staged.filter((f) => f.path.toLowerCase().includes(q));
  });

  const mineUnstagedAll = $derived(
    repoStatus.unstaged.filter((f) => f.origin !== "external"),
  );
  const externalUnstagedAll = $derived(
    repoStatus.unstaged.filter((f) => f.origin === "external"),
  );
  const stagedExternalCount = $derived(
    repoStatus.staged.filter((f) => f.origin === "external").length,
  );
  const stagedEditedOnExternalCount = $derived(
    repoStatus.staged.filter((f) => f.origin === "mine_on_external").length,
  );

  const filteredMine = $derived.by(() => {
    const q = changeFilter.trim().toLowerCase();
    return !q ? mineUnstagedAll : mineUnstagedAll.filter((f) => f.path.toLowerCase().includes(q));
  });

  const filteredExternal = $derived.by(() => {
    const q = changeFilter.trim().toLowerCase();
    return !q ? externalUnstagedAll : externalUnstagedAll.filter((f) => f.path.toLowerCase().includes(q));
  });

  function pushSectionItems(
    rows: ChangeRow[],
    section: "staged" | "mine" | "external",
    prefix: string,
    items: FileChange[],
  ) {
    if (viewMode === "flat") {
      for (const ch of items) {
        rows.push({ kind: "file", key: `${prefix}:${ch.path}`, section, change: ch });
      }
      return;
    }
    const groups = new Map<string, FileChange[]>();
    for (const ch of items) {
      const gk = parseObjectPath(ch.path).groupKey;
      let arr = groups.get(gk);
      if (!arr) {
        arr = [];
        groups.set(gk, arr);
      }
      arr.push(ch);
    }
    const sortedKeys = Array.from(groups.keys()).sort();
    for (const gk of sortedKeys) {
      const list = groups.get(gk)!;
      const gKey = `g:${section}:${gk}`;
      const isCollapsed = Boolean(collapsedGroups[gKey]);
      rows.push({
        kind: "subgroup",
        key: gKey,
        section,
        label: gk,
        paths: list.map((f) => f.path),
        collapsed: isCollapsed,
      });
      if (!isCollapsed) {
        for (const ch of list) {
          rows.push({ kind: "file", key: `${prefix}:${ch.path}`, section, change: ch });
        }
      }
    }
  }

  const changeRows = $derived.by<ChangeRow[]>(() => {
    const rows: ChangeRow[] = [];
    if (filteredStaged.length > 0 || repoStatus.staged.length > 0) {
      rows.push({ kind: "header", key: "h:staged", section: "staged", count: filteredStaged.length });
      pushSectionItems(rows, "staged", "s", filteredStaged);
    }

    rows.push({ kind: "header", key: "h:mine", section: "mine", count: filteredMine.length });
    if (filteredMine.length === 0) {
      if (filteredStaged.length === 0 && filteredExternal.length === 0) {
        rows.push({
          kind: "empty",
          key: "empty:clean",
          text: changeFilter.trim()
            ? "No changed objects match filter."
            : "Working tree clean. Run Sync Now to check for DB changes.",
        });
      } else if (!changeFilter.trim()) {
        rows.push({
          kind: "empty",
          key: "empty:mine",
          text: "No local DBX changes in My Changeset.",
        });
      }
    } else {
      pushSectionItems(rows, "mine", "u", filteredMine);
    }

    if (filteredExternal.length > 0 || externalUnstagedAll.length > 0) {
      rows.push({ kind: "header", key: "h:external", section: "external", count: filteredExternal.length });
      if (externalExpanded) {
        pushSectionItems(rows, "external", "e", filteredExternal);
      }
    }
    return rows;
  });

  const fileRowIndices = $derived.by(() => {
    const out: Array<{ rowIdx: number; key: string; change: FileChange }> = [];
    for (let i = 0; i < changeRows.length; i++) {
      const r = changeRows[i];
      if (r.kind === "file") out.push({ rowIdx: i, key: r.key, change: r.change });
    }
    return out;
  });

  const selectedFileChanges = $derived.by(() => {
    const out: FileChange[] = [];
    for (const item of fileRowIndices) {
      if (selectedKeys[item.key]) out.push(item.change);
    }
    return out;
  });
  const selectedUnstaged = $derived(selectedFileChanges.filter((f) => !f.staged));
  const selectedStaged = $derived(selectedFileChanges.filter((f) => f.staged));

  const activeViewerChange = $derived.by<FileChange | null>(() => {
    if (viewerMode !== "diff" || !viewerPath) return null;
    const list = viewerStaged ? repoStatus.staged : repoStatus.unstaged;
    return list.find((f) => f.path === viewerPath) || null;
  });

  const vStart = $derived(Math.max(0, Math.floor(changesScrollTop / ROW_H) - OVERSCAN));
  const vEnd = $derived(
    Math.min(changeRows.length, Math.ceil((changesScrollTop + changesViewportH) / ROW_H) + OVERSCAN),
  );
  const visibleChangeRows = $derived(
    changeRows.slice(vStart, vEnd).map((row, i) => ({
      row,
      top: (vStart + i) * ROW_H,
      parsed: row.kind === "file" ? parseObjectPath(row.change.path) : null,
    })),
  );

  const filteredLocalBranches = $derived.by(() => {
    const q = branchFilter.trim().toLowerCase();
    if (!q) return branches.local;
    return branches.local.filter((b) => b.toLowerCase().includes(q));
  });

  let toastTimer: ReturnType<typeof setTimeout> | undefined;
  function showToast(msg: string, kind: "ok" | "err" | "warn" = "ok") {
    toastMsg = msg;
    toastKind = kind;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => (toastMsg = ""), kind === "err" ? 9000 : 3800);
  }

  function isEditableTarget(el: EventTarget | null): boolean {
    if (!(el instanceof HTMLElement)) return false;
    const tag = el.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || el.isContentEditable;
  }

  function scrollRowIntoView(rowIdx: number) {
    if (!changesScrollEl) return;
    const top = rowIdx * ROW_H;
    const bottom = top + ROW_H;
    if (top < changesScrollEl.scrollTop) {
      changesScrollEl.scrollTop = Math.max(0, top - ROW_H);
    } else if (bottom > changesScrollEl.scrollTop + changesScrollEl.clientHeight) {
      changesScrollEl.scrollTop = bottom - changesScrollEl.clientHeight + ROW_H;
    }
  }

  function moveCursor(delta: number) {
    if (fileRowIndices.length === 0) return;
    const curPos = fileRowIndices.findIndex((x) => x.key === cursorKey);
    const nextPos =
      curPos < 0
        ? delta > 0
          ? 0
          : fileRowIndices.length - 1
        : Math.max(0, Math.min(fileRowIndices.length - 1, curPos + delta));
    const target = fileRowIndices[nextPos];
    cursorKey = target.key;
    selectedKeys = { [target.key]: true };
    lastClickedKey = target.key;
    scrollRowIntoView(target.rowIdx);
    scheduleOpenDiff(target.change);
  }

  // Global keyboard-first shortcuts
  $effect(() => {
    function onKeydown(e: KeyboardEvent) {
      if ((e.ctrlKey || e.metaKey) && e.shiftKey && e.key.toLowerCase() === "o") {
        e.preventDefault();
        if (fuzzyOpen || deployOpen || settingsOpen || confirmState.open) return;
        if (workspaces.length > 0) {
          wsPickerOpen = !wsPickerOpen;
          if (wsPickerOpen) branchMenuOpen = false;
        }
        return;
      }
      if ((e.ctrlKey || e.metaKey) && (e.key.toLowerCase() === "k" || e.key.toLowerCase() === "p")) {
        e.preventDefault();
        if (activeWorkspace) fuzzyOpen = true;
        return;
      }
      if (fuzzyOpen || deployOpen || settingsOpen || confirmState.open) return;

      if (e.key === "Escape") {
        if (wsPickerOpen) {
          wsPickerOpen = false;
        } else if (branchMenuOpen) {
          branchMenuOpen = false;
        } else if (Object.keys(selectedKeys).length > 1) {
          selectedKeys = cursorKey ? { [cursorKey]: true } : {};
        }
        return;
      }

      if (isEditableTarget(e.target)) return;

      if (e.key === "ArrowDown" || e.key === "j") {
        e.preventDefault();
        moveCursor(1);
      } else if (e.key === "ArrowUp" || e.key === "k") {
        e.preventDefault();
        moveCursor(-1);
      } else if (e.key === " " || e.key === "s") {
        const targets = selectedFileChanges.length > 0
          ? selectedFileChanges
          : (() => {
              const found = fileRowIndices.find((x) => x.key === cursorKey);
              return found ? [found.change] : [];
            })();
        if (targets.length > 0) {
          e.preventDefault();
          const allStaged = targets.every((t) => t.staged);
          if (allStaged) {
            optimisticUnstage(targets.map((t) => t.path));
          } else {
            optimisticStage(targets.filter((t) => !t.staged).map((t) => t.path));
          }
        }
      } else if (e.key === "/") {
        e.preventDefault();
        filterInputEl?.focus();
      } else if (e.key === "r" && !e.ctrlKey && !e.metaKey) {
        e.preventDefault();
        void refreshGitStatus(false);
      }
    }
    window.addEventListener("keydown", onKeydown);
    return () => window.removeEventListener("keydown", onKeydown);
  });

  // Optional background polling timer
  $effect(() => {
    const ws = activeWorkspace;
    const cfg = teamConfig;
    if (!ws || !cfg || !ws.pollingEnabled) return;
    const ms = Math.max(15, ws.pollingSeconds || 60) * 1000;
    const id = setInterval(() => {
      if (!syncing) void handleSyncNow(true);
    }, ms);
    return () => clearInterval(id);
  });

  // Initialize DBX Plugin Host & Theme
  $effect(() => {
    const api = window.dbxPlugin;
    if (!api) {
      showToast("window.dbxPlugin unavailable — open inside DBX or dbx-plugin dev.", "err");
      return;
    }

    let offEvent: (() => void) | undefined;
    let offHostEvent: (() => void) | undefined;
    let offCtx: (() => void) | undefined;

    function applyTheme() {
      const appearance = api.theme?.appearance;
      if (appearance === "light" || appearance === "dark") {
        document.documentElement.dataset.theme = appearance;
      } else if (window.matchMedia?.("(prefers-color-scheme: light)").matches) {
        document.documentElement.dataset.theme = "light";
      } else {
        document.documentElement.dataset.theme = "dark";
      }
    }
    applyTheme();

    api.ready.then(async (ctx) => {
      ready = true;
      applyTheme();
      capabilities = api.capabilities || {};
      const [conns] = await Promise.all([
        listConnections().catch(() => [] as DbxConnectionSummary[]),
        loadWorkspaces(ctx),
      ]);
      connections = conns;

      offCtx = api.onContext(async (nextCtx) => {
        applyTheme();
        const connId = String(nextCtx?.connectionId || nextCtx?.id || "");
        if (connId) {
          const match = workspaces.find((w) => w.connectionId === connId);
          if (match && match.id !== activeWorkspaceId) {
            await selectWorkspace(match.id);
          }
        }
      });

      if (api.onEvent) {
        offEvent = api.onEvent((ev) => {
          if (ev.method === "dbsync/ddlDetected") {
            const payload = ev.params as { workspaceId: string; events: PendingDDLEvent[] };
            if (payload?.workspaceId === activeWorkspaceId && activeWorkspace && teamConfig) {
              enqueueRealtimeEvents(payload.events || []);
            }
          }
        });
      }

      if (api.onHostEvent) {
        offHostEvent = api.onHostEvent((obs) => {
          if (obs.kind !== "query.finished" || !obs.connectionId) return;
          if (!activeWorkspace || obs.connectionId !== activeWorkspace.connectionId) return;
          const payload = obs.payload || {};
          const scope = String(payload.scope || "").toLowerCase();
          const sql = String(payload.sql || "");
          const status = String(payload.status || "").toLowerCase();
          if (!sql) return;
          if (status && !["ok", "success", "succeeded", "completed"].includes(status)) return;
          if (scope === "batch" && sql.includes(";")) return;
          if (obs.id) {
            if (seenHostObsIds.has(obs.id)) return;
            seenHostObsIds.add(obs.id);
            if (seenHostObsIds.size > 512) {
              const first = seenHostObsIds.values().next().value;
              if (first != null) seenHostObsIds.delete(first);
            }
          }
          void invoke<{ matched: boolean; duplicate?: boolean; event?: PendingDDLEvent }>(
            "dbsync/observation/parse",
            {
              workspaceId: activeWorkspace.id,
              id: obs.id || 0,
              database: obs.database || "",
              schema: String(payload.schema || ""),
              sql,
            },
          )
            .then((res) => {
              if (res?.matched && res.event) {
                enqueueRealtimeEvents([res.event]);
              }
            })
            .catch(() => {});
        });
      }
    });

    return () => {
      offEvent?.();
      offHostEvent?.();
      offCtx?.();
    };
  });

  async function loadWorkspaces(ctx?: Record<string, unknown>) {
    try {
      const res = await invoke<{ workspaces: WorkspaceMapping[] }>("dbsync/workspaces/list");
      workspaces = res.workspaces || [];
      const ctxConnId = String(ctx?.connectionId || ctx?.id || "");
      const preferred = workspaces.find((w) => w.connectionId === ctxConnId) || workspaces[0];
      if (preferred) {
        await selectWorkspace(preferred.id);
      } else if (workspaces.length === 0) {
        editingWorkspace = null;
      }
    } catch (e) {
      showToast(String(e), "err");
    }
  }

  async function selectWorkspace(id: string) {
    activeWorkspaceId = id;
    userEditedCommit = false;
    userToggledExternal = false;
    cursorKey = "";
    selectedKeys = {};
    viewerPath = "";
    viewerContent = "";
    const ws = workspaces.find((w) => w.id === id);
    if (!ws) return;

    // Instant 0ms restore from in-memory cache while refreshing in parallel.
    const cached = workspaceCache.get(id);
    if (cached) {
      repoStatus = cached.repoStatus;
      branchGuard = cached.branchGuard;
      teamConfig = cached.teamConfig;
      lastSyncedLabel = cached.lastSyncedLabel;
      stateObjectCount = cached.stateObjectCount;
      lockfileInfo = cached.lockfileInfo;
    } else {
      stateObjectCount = 0;
      lockfileInfo = null;
    }

    const [cfgRes, sumRes] = await Promise.all([
      invoke<{ config: TeamConfig }>("dbsync/config/get", {
        repoPath: ws.repoPath,
        dialect: ws.dialect,
      }).catch((e) => {
        showToast(String(e), "err");
        return null;
      }),
      invoke<{
        lastSyncedMs: number;
        objectCount: number;
        lockEnabled?: boolean;
        lockExists?: boolean;
        lockObjectCount?: number;
        hydrated?: boolean;
      }>("dbsync/state/summary", {
        workspaceId: id,
      }).catch(() => null),
      refreshGitStatus(Boolean(cached)),
    ]);

    if (activeWorkspaceId !== id) return;
    if (cfgRes) teamConfig = cfgRes.config;
    if (sumRes) {
      stateObjectCount = sumRes.objectCount || 0;
      if (sumRes.lockEnabled !== undefined) {
        lockfileInfo = {
          enabled: sumRes.lockEnabled,
          exists: Boolean(sumRes.lockExists),
          objectCount: sumRes.lockObjectCount || 0,
        };
      }
      lastSyncedLabel = sumRes.lastSyncedMs
        ? `${new Date(sumRes.lastSyncedMs).toLocaleTimeString()} · ${sumRes.objectCount.toLocaleString()} objs`
        : sumRes.objectCount > 0
          ? `${sumRes.objectCount.toLocaleString()} objs (lockfile)`
          : "Never synced";
      if (sumRes.hydrated && sumRes.objectCount > 0) {
        appendLog({
          level: "ok",
          scope: `${ws.name} · lockfile`,
          message: `Hydrated ${sumRes.objectCount.toLocaleString()} object(s) from .dbsync.lock (ready without initial sync)`,
        });
        showToast(`Loaded ${sumRes.objectCount.toLocaleString()} objects from .dbsync.lock`);
      }
    } else if (!cached) {
      lastSyncedLabel = "Never synced";
    }
    saveWorkspaceCache(id);
  }

  function saveWorkspaceCache(wsId: string) {
    workspaceCache.set(wsId, {
      repoStatus,
      branchGuard,
      teamConfig,
      lastSyncedLabel,
      stateObjectCount,
      lockfileInfo,
    });
  }

  async function handleGenerateLockfile() {
    if (!activeWorkspace || lockGenerating) return;
    lockGenerating = true;
    try {
      const res = await invoke<{ ok: boolean; summary: LockfileSummary }>(
        "dbsync/lockfile/export",
        { workspaceId: activeWorkspace.id },
        60000,
      );
      const count = res.summary?.objectCount || 0;
      lockfileInfo = {
        enabled: true,
        exists: true,
        objectCount: count,
      };
      appendLog({
        level: "ok",
        scope: `${activeWorkspace.name} · lockfile`,
        message: `Generated .dbsync.lock (${count.toLocaleString()} objects) — ready to stage & commit`,
      });
      showToast(`Generated .dbsync.lock (${count.toLocaleString()} objects)`);
      await refreshGitStatus(true);
    } catch (e) {
      showToast(`Generate .dbsync.lock failed: ${e}`, "err");
    } finally {
      lockGenerating = false;
    }
  }

  let statusReqSeq = 0;
  async function refreshGitStatus(silent = false) {
    const ws = activeWorkspace;
    if (!ws) return;
    const req = ++statusReqSeq;
    const showBusy = !silent && !gitBusy;
    if (showBusy) {
      gitBusy = true;
      gitBusyLabel = "Refreshing Git status…";
    }
    try {
      const res = await invoke<GitStatusResponse>(
        "dbsync/git/status",
        { workspaceId: ws.id },
        60000,
      );
      if (req !== statusReqSeq || activeWorkspaceId !== ws.id) return;
      repoStatus = res.status;
      branchGuard = res.branchGuard || null;
      if (res.lockfile) {
        lockfileInfo = {
          enabled: res.lockfile.enabled,
          exists: res.lockfile.exists,
          objectCount: res.lockfile.objectCount,
        };
        if (res.lockfile.hydrated) {
          const cnt = res.lockfile.mergedCount || res.lockfile.objectCount;
          stateObjectCount = res.lockfile.objectCount;
          lastSyncedLabel = `${new Date().toLocaleTimeString()} · ${res.lockfile.objectCount.toLocaleString()} objs (lockfile)`;
          appendLog({
            level: "ok",
            scope: `${ws.name} · lockfile`,
            message: `Synced ${cnt.toLocaleString()} object update(s) from .dbsync.lock`,
          });
          showToast(`Synced ${cnt.toLocaleString()} object(s) from .dbsync.lock`);
        }
      }
      if (!userEditedCommit && res.suggestedCommit) {
        commitMessage = res.suggestedCommit;
      }
      // Auto-collapse External DB Updates when noisy (>20 files) unless user manually toggled it.
      if (!userToggledExternal) {
        const extCount = res.status.unstaged.filter((f) => f.origin === "external").length;
        externalExpanded = extCount <= 20;
      }
      saveWorkspaceCache(ws.id);
    } catch (e) {
      appendLog({ level: "err", scope: "git:status", message: String(e) });
      if (!silent) showToast(String(e), "err");
    } finally {
      if (showBusy && req === statusReqSeq) {
        gitBusy = false;
        gitBusyLabel = "";
      }
    }
  }

  // --- Optimistic Stage / Unstage Background Queue (instant <1ms UI, debounced reconcile) ---
  interface QueuedGitOp {
    workspaceId: string;
    op: "stage" | "unstage";
    paths: string[];
  }
  const gitOpQueue: QueuedGitOp[] = [];
  let gitQueueRunning = false;
  let reconcileTimer: ReturnType<typeof setTimeout> | undefined;

  function enqueueGitOp(op: "stage" | "unstage", paths: string[]) {
    if (!activeWorkspace || paths.length === 0) return;
    const wsId = activeWorkspace.id;
    const last = gitOpQueue[gitOpQueue.length - 1];
    if (last && last.workspaceId === wsId && last.op === op) {
      last.paths.push(...paths);
    } else {
      gitOpQueue.push({ workspaceId: wsId, op, paths: [...paths] });
    }
    pendingOptimisticCount++;
    void drainGitQueue();
  }

  async function drainGitQueue() {
    if (gitQueueRunning) return;
    gitQueueRunning = true;
    let hadError = false;
    try {
      while (gitOpQueue.length > 0) {
        const job = gitOpQueue.shift()!;
        const uniquePaths = Array.from(new Set(job.paths));
        try {
          await invoke(
            job.op === "stage" ? "dbsync/git/stage" : "dbsync/git/unstage",
            { workspaceId: job.workspaceId, paths: uniquePaths },
            120000,
          );
        } catch (e) {
          hadError = true;
          appendLog({ level: "err", scope: `git:${job.op}`, message: String(e) });
          showToast(String(e), "err");
        } finally {
          pendingOptimisticCount = Math.max(0, pendingOptimisticCount - 1);
        }
      }
    } finally {
      gitQueueRunning = false;
      clearTimeout(reconcileTimer);
      reconcileTimer = setTimeout(
        () => void refreshGitStatus(true),
        hadError ? 50 : 320,
      );
    }
  }

  function optimisticStage(paths: string[]) {
    if (!activeWorkspace || paths.length === 0) return;
    const pathSet = new Set(paths);
    const moved: FileChange[] = [];
    const remainingUnstaged: FileChange[] = [];
    for (const ch of repoStatus.unstaged) {
      if (pathSet.has(ch.path)) {
        moved.push({
          ...ch,
          staged: true,
          untracked: false,
          status: ch.status === "U" ? "A" : ch.status,
        });
      } else {
        remainingUnstaged.push(ch);
      }
    }
    if (moved.length === 0) return;
    const existingStaged = repoStatus.staged.filter((s) => !pathSet.has(s.path));
    repoStatus = {
      ...repoStatus,
      staged: [...existingStaged, ...moved],
      unstaged: remainingUnstaged,
    };
    if (viewerMode === "diff" && !viewerStaged && pathSet.has(viewerPath)) {
      viewerStaged = true;
    }
    selectedKeys = {};
    enqueueGitOp("stage", paths);
  }

  function optimisticUnstage(paths: string[]) {
    if (!activeWorkspace || paths.length === 0) return;
    const pathSet = new Set(paths);
    const moved: FileChange[] = [];
    const remainingStaged: FileChange[] = [];
    for (const ch of repoStatus.staged) {
      if (pathSet.has(ch.path)) {
        moved.push({
          ...ch,
          staged: false,
          untracked: ch.status === "A",
          status: ch.status === "A" ? "U" : ch.status,
        });
      } else {
        remainingStaged.push(ch);
      }
    }
    if (moved.length === 0) return;
    const existingUnstaged = repoStatus.unstaged.filter((u) => !pathSet.has(u.path));
    repoStatus = {
      ...repoStatus,
      staged: remainingStaged,
      unstaged: [...existingUnstaged, ...moved],
    };
    if (viewerMode === "diff" && viewerStaged && pathSet.has(viewerPath)) {
      viewerStaged = false;
    }
    selectedKeys = {};
    enqueueGitOp("unstage", paths);
  }

  // Bulk stage/unstage (byte-chunked <=150 KB to stay well under DBX bridge limits; uses single-process pathspec or git add -A)
  async function bulkStage(paths: string[]) {
    if (!activeWorkspace) return;
    if (paths.length > 0 && paths.length <= 250) {
      optimisticStage(paths);
      return;
    }
    gitBusy = true;
    try {
      if (paths.length === 0) {
        gitBusyLabel = "Staging all files…";
        await invoke("dbsync/git/stage", { workspaceId: activeWorkspace.id, paths: [] }, 150000);
      } else {
        const chunks = chunkPathsByBytes(paths, 150_000);
        for (let i = 0; i < chunks.length; i++) {
          gitBusyLabel =
            chunks.length > 1
              ? `Staging ${paths.length.toLocaleString()} file(s) (batch ${i + 1}/${chunks.length})…`
              : `Staging ${paths.length.toLocaleString()} file(s)…`;
          await invoke("dbsync/git/stage", { workspaceId: activeWorkspace.id, paths: chunks[i] }, 150000);
        }
      }
      await refreshGitStatus(true);
    } catch (e) {
      appendLog({ level: "err", scope: "git:stage", message: String(e) });
      logOpen = true;
      showToast(String(e), "err");
      await refreshGitStatus(true);
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  async function bulkUnstage(paths: string[]) {
    if (!activeWorkspace) return;
    if (paths.length > 0 && paths.length <= 250) {
      optimisticUnstage(paths);
      return;
    }
    gitBusy = true;
    try {
      if (paths.length === 0) {
        gitBusyLabel = "Unstaging all files…";
        await invoke("dbsync/git/unstage", { workspaceId: activeWorkspace.id, paths: [] }, 150000);
      } else {
        const chunks = chunkPathsByBytes(paths, 150_000);
        for (let i = 0; i < chunks.length; i++) {
          gitBusyLabel =
            chunks.length > 1
              ? `Unstaging ${paths.length.toLocaleString()} file(s) (batch ${i + 1}/${chunks.length})…`
              : `Unstaging ${paths.length.toLocaleString()} file(s)…`;
          await invoke("dbsync/git/unstage", { workspaceId: activeWorkspace.id, paths: chunks[i] }, 150000);
        }
      }
      await refreshGitStatus(true);
    } catch (e) {
      appendLog({ level: "err", scope: "git:unstage", message: String(e) });
      logOpen = true;
      showToast(String(e), "err");
      await refreshGitStatus(true);
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  function enqueueRealtimeEvents(events: PendingDDLEvent[]) {
    if (!events.length || !activeWorkspace || !teamConfig) return;
    if (syncing) {
      const desc = events
        .map((e) => `${e.parsed.action} ${e.parsed.type || ""} ${e.parsed.schema ? `${e.parsed.schema}.` : ""}${e.parsed.name || ""}`.trim())
        .join(", ");
      appendLog({
        level: "info",
        scope: `${activeWorkspace.name} · realtime`,
        message: `Queued DDL while sync is running: ${desc || "unknown"}`,
      });
      realtimeQueue.push(...events);
      return;
    }
    realtimeQueue.push(...events);
    const batch = realtimeQueue;
    realtimeQueue = [];
    void handleRealtimeDDL(activeWorkspace, teamConfig, batch);
  }

  /** Processes DDL events that arrived while a sync was running. */
  function flushRealtimeQueue() {
    if (realtimeQueue.length === 0 || !activeWorkspace || !teamConfig) return;
    const nextBatch = realtimeQueue;
    realtimeQueue = [];
    void handleRealtimeDDL(activeWorkspace, teamConfig, nextBatch);
  }

  async function handleRealtimeDDL(
    ws: WorkspaceMapping,
    cfg: TeamConfig,
    events: PendingDDLEvent[],
  ) {
    syncing = true;
    syncProgress = "DDL detected — syncing…";
    syncPercent = 40;
    const desc = events
      .map((e) => `${e.parsed.action} ${e.parsed.type || ""} ${e.parsed.schema ? `${e.parsed.schema}.` : ""}${e.parsed.name || ""}`.trim())
      .join(", ");
    appendLog({
      level: "step",
      scope: `${ws.name} · realtime`,
      message: `DDL detected (${events.length}): ${desc || "unknown"}`,
    });
    try {
      const rep = await runTargetedSync(ws, events, cfg, (m) => (syncProgress = m));
      const total = rep.added.length + rep.updated.length + rep.deleted.length;
      lastSyncedLabel = new Date().toLocaleTimeString();
      appendLog({
        level: total > 0 ? "ok" : "info",
        scope: `${ws.name} · realtime`,
        message: `Auto-sync done: +${rep.added.length} ~${rep.updated.length} -${rep.deleted.length} (${rep.unchanged} unchanged)`,
        elapsedMs: rep.durationMs,
      });
      logFailedFiles(ws, rep);
      if (rep.pendingDeletes?.length) handlePendingDeletes(ws, rep.pendingDeletes, true);
      if (total > 0) {
        showToast(`Auto-synced ${total} object(s) in ${rep.durationMs}ms`);
        await refreshGitStatus(true);
      }
    } catch (e) {
      appendLog({
        level: "err",
        scope: `${ws.name} · realtime`,
        message: `Auto-sync failed: ${e}`,
      });
      showToast(`Auto-sync failed: ${e}`, "err");
    } finally {
      syncing = false;
      syncProgress = "";
      syncPercent = 0;
      flushRealtimeQueue();
    }
  }

  function logFailedFiles(ws: WorkspaceMapping, rep: SyncReport) {
    if (!rep.failed?.length) return;
    for (const f of rep.failed.slice(0, 10)) {
      appendLog({ level: "err", scope: `${ws.name} · file`, message: `${f.path}: ${f.error}` });
    }
    appendLog({
      level: "warn",
      scope: `${ws.name} · file`,
      message: `${rep.failed.length} file(s) could not be updated on disk; the next sync retries them.`,
    });
  }

  // Background polling must not reopen or repeat the same warning on every tick.
  let announcedDeletes = "";

  function handlePendingDeletes(ws: WorkspaceMapping, pending: PendingDelete[], silent: boolean) {
    const total = pending.reduce((n, p) => n + p.count, 0);
    const signature = `${ws.id}:${pending.map((p) => p.token).join(",")}`;
    if (silent) {
      if (announcedDeletes !== signature) {
        showToast(`${total.toLocaleString()} object(s) not found in the DB. Run Sync Now to review.`, "warn");
      }
      announcedDeletes = signature;
      return;
    }
    announcedDeletes = signature;
    const why: Record<PendingDelete["reason"], string> = {
      no_match:
        "None of the tracked objects were found. This usually means a wrong connection, an empty schema filter or missing privileges.",
      mass_delete: "This is an unusually large share of the tracked objects. Check the connection and schema filter first.",
      oracle_visibility:
        "Oracle hides objects when a grant is revoked, so they may still exist. Confirm only if they were really dropped.",
    };
    const parts = pending.map((p) => {
      const names = p.sample.slice(0, 8).join("\n");
      const more = p.count > 8 ? `\n… and ${(p.count - 8).toLocaleString()} more` : "";
      return `${p.database || "(default)"}: ${p.count.toLocaleString()} of ${p.tracked.toLocaleString()} object(s) not found.\n${why[p.reason]}\n\n${names}${more}`;
    });
    confirmState = {
      open: true,
      title: `Delete ${total.toLocaleString()} local file(s)?`,
      message: `${parts.join("\n\n")}\n\nNothing has been deleted yet. Files you edited locally are kept as conflicts.`,
      confirmLabel: `Delete ${total.toLocaleString()} file(s)`,
      danger: true,
      action: async () => {
        confirmState.open = false;
        if (syncing) {
          showToast("A sync is running. Run Sync Now again to review the deletions.", "warn");
          return;
        }
        syncing = true;
        syncProgress = "Deleting dropped objects…";
        try {
          let deleted = 0;
          for (const p of pending) {
            const rep = await confirmPendingDelete(ws.id, p);
            deleted += rep.deleted.length;
            logFailedFiles(ws, rep);
          }
          appendLog({ level: "ok", scope: `${ws.name} · delete`, message: `Deleted ${deleted} confirmed file(s)` });
          showToast(`Deleted ${deleted.toLocaleString()} file(s)`);
          if (activeWorkspace?.id === ws.id) await refreshGitStatus(true);
        } catch (e) {
          showToast(`Delete failed: ${e}`, "err");
        } finally {
          syncing = false;
          syncProgress = "";
          flushRealtimeQueue();
        }
      },
    };
  }

  async function handleSyncNow(silent = false) {
    if (!activeWorkspace || !teamConfig || syncing) return;
    const syncedWs = activeWorkspace;
    syncing = true;
    syncCancelRequested = false;
    syncProgress = "Starting sync…";
    syncPercent = 4;
    // Never force-open Log Drawer on normal sync — sleek inline progress strip handles visibility.
    try {
      const rep = await runHostSync(activeWorkspace, teamConfig, {
        onProgress: (m, pct) => {
          syncProgress = m;
          if (pct != null) syncPercent = pct;
        },
        onLog: appendLog,
        isCancelled: () => syncCancelRequested,
      });
      syncPercent = 100;
      const sumAfter = await invoke<{ lastSyncedMs: number; objectCount: number }>("dbsync/state/summary", {
        workspaceId: activeWorkspace.id,
      }).catch(() => null);
      if (sumAfter) {
        stateObjectCount = sumAfter.objectCount || 0;
        lastSyncedLabel = `${new Date(sumAfter.lastSyncedMs || Date.now()).toLocaleTimeString()} · ${stateObjectCount.toLocaleString()} objs`;
      } else {
        lastSyncedLabel = new Date().toLocaleTimeString();
      }
      const parts = [
        rep.added.length ? `+${rep.added.length}` : "",
        rep.updated.length ? `~${rep.updated.length}` : "",
        rep.deleted.length ? `-${rep.deleted.length}` : "",
        rep.renamed ? `${rep.renamed} renamed` : "",
        rep.conflicts?.length ? `${rep.conflicts.length} conflict` : "",
      ].filter(Boolean);
      if (rep.conflicts?.length) {
        appendLog({
          level: "warn",
          scope: `${activeWorkspace.name} · conflict`,
          message: `Skipped overwriting ${rep.conflicts.length} local file(s): ${rep.conflicts.slice(0, 5).join(", ")}${rep.conflicts.length > 5 ? "…" : ""}`,
        });
      }
      if (!silent || parts.length > 0) {
        const suffix = rep.failed?.length
          ? ` (${rep.failed.length} file(s) failed, see log)`
          : rep.skippedDelete
            ? " (delete guard active)"
            : "";
        const secs = rep.durationMs >= 1000 ? `${(rep.durationMs / 1000).toFixed(1)}s` : `${rep.durationMs}ms`;
        showToast(
          parts.length
            ? `Synced ${parts.join(" ")} in ${secs}${suffix}`
            : `Up to date (${rep.unchanged.toLocaleString()} unchanged, ${secs})${suffix}`,
          rep.conflicts?.length || rep.skippedDelete || rep.failed?.length ? "warn" : "ok",
        );
      }
      logFailedFiles(syncedWs, rep);
      await refreshGitStatus(true);
      if (rep.pendingDeletes?.length) handlePendingDeletes(syncedWs, rep.pendingDeletes, silent);
    } catch (e) {
      logOpen = true;
      showToast(`Sync failed: ${e}`, "err");
    } finally {
      syncing = false;
      syncCancelRequested = false;
      syncProgress = "";
      syncPercent = 0;
      flushRealtimeQueue();
    }
  }

  function scheduleOpenDiff(change: FileChange) {
    clearTimeout(diffDebounceTimer);
    diffDebounceTimer = setTimeout(() => void openDiff(change), 55);
  }

  async function openDiff(change: FileChange) {
    if (!activeWorkspace) return;
    const req = ++diffReqSeq;
    viewerMode = "diff";
    viewerPath = change.path;
    viewerStaged = change.staged;
    viewerLoading = true;
    try {
      const res = await invoke<{ diff: string }>("dbsync/git/diff", {
        workspaceId: activeWorkspace.id,
        path: change.path,
        staged: change.staged,
        untracked: Boolean(change.untracked),
      });
      if (req !== diffReqSeq) return;
      viewerContent = res.diff || "";
    } catch (e) {
      if (req !== diffReqSeq) return;
      viewerContent = "";
      showToast(String(e), "err");
    } finally {
      if (req === diffReqSeq) viewerLoading = false;
    }
  }

  async function openFilePreview(path: string) {
    if (!activeWorkspace) return;
    const req = ++diffReqSeq;
    viewerMode = "file";
    viewerPath = path;
    viewerStaged = false;
    viewerLoading = true;
    try {
      const res = await invoke<{ content: string }>("dbsync/file/read", {
        workspaceId: activeWorkspace.id,
        path,
      });
      if (req !== diffReqSeq) return;
      viewerContent = res.content || "";
    } catch (e) {
      if (req !== diffReqSeq) return;
      viewerContent = "";
      showToast(String(e), "err");
    } finally {
      if (req === diffReqSeq) viewerLoading = false;
    }
  }

  function handleFileRowClick(e: MouseEvent, rowKey: string, change: FileChange) {
    cursorKey = rowKey;
    if (e.shiftKey && lastClickedKey) {
      const a = fileRowIndices.findIndex((x) => x.key === lastClickedKey);
      const b = fileRowIndices.findIndex((x) => x.key === rowKey);
      if (a >= 0 && b >= 0) {
        const [lo, hi] = a < b ? [a, b] : [b, a];
        const next: Record<string, boolean> = { ...selectedKeys };
        for (let i = lo; i <= hi; i++) next[fileRowIndices[i].key] = true;
        selectedKeys = next;
        void openDiff(change);
        return;
      }
    }
    if (e.ctrlKey || e.metaKey) {
      const next = { ...selectedKeys };
      if (next[rowKey]) delete next[rowKey];
      else next[rowKey] = true;
      selectedKeys = next;
      lastClickedKey = rowKey;
      void openDiff(change);
      return;
    }
    selectedKeys = { [rowKey]: true };
    lastClickedKey = rowKey;
    void openDiff(change);
  }

  function confirmDiscardBatch(changes: FileChange[]) {
    if (!activeWorkspace || changes.length === 0) return;
    const unstaged = changes.filter((c) => !c.staged);
    if (unstaged.length === 0) return;
    const label = unstaged.length === 1 ? `"${unstaged[0].path}"` : `${unstaged.length} selected file(s)`;
    confirmState = {
      open: true,
      title: "Discard local changes",
      message: `Discard local changes to ${label}? This cannot be undone.`,
      confirmLabel: "Discard",
      danger: true,
      action: async () => {
        confirmState.open = false;
        gitBusy = true;
        gitBusyLabel = `Discarding ${unstaged.length} file(s)…`;
        try {
          const tracked = unstaged.filter((c) => !c.untracked).map((c) => c.path);
          const untracked = unstaged.filter((c) => c.untracked).map((c) => c.path);
          // New files first: when an object was renamed, its old file can only be tracked again
          // once the new one is gone.
          for (const chunk of chunkPathsByBytes(untracked, 150_000)) {
            await invoke(
              "dbsync/git/discard",
              {
                workspaceId: activeWorkspace!.id,
                paths: chunk,
                untracked: true,
              },
              120000,
            );
          }
          for (const chunk of chunkPathsByBytes(tracked, 150_000)) {
            await invoke(
              "dbsync/git/discard",
              {
                workspaceId: activeWorkspace!.id,
                paths: chunk,
                untracked: false,
              },
              120000,
            );
          }
          const discardedSet = new Set(unstaged.map((c) => c.path));
          if (discardedSet.has(viewerPath)) {
            viewerPath = "";
            viewerContent = "";
          }
          selectedKeys = {};
          await refreshGitStatus(true);
        } catch (e) {
          showToast(String(e), "err");
        } finally {
          gitBusy = false;
          gitBusyLabel = "";
        }
      },
    };
  }

  function confirmDiscardExternal(pullAfter: boolean) {
    if (!activeWorkspace || externalUnstagedAll.length === 0) return;
    confirmState = {
      open: true,
      title: pullAfter ? "Discard External Updates & Pull" : "Discard External DB Updates",
      message: pullAfter
        ? `Discard ${externalUnstagedAll.length.toLocaleString()} untouched External DB Update(s) and run git pull? Your My Changeset files and staged files will NOT be touched.`
        : `Discard ${externalUnstagedAll.length.toLocaleString()} untouched External DB Update(s)? Your My Changeset files and staged files will NOT be touched.`,
      confirmLabel: pullAfter ? "Discard & Pull" : "Discard External",
      danger: true,
      action: async () => {
        confirmState.open = false;
        gitBusy = true;
        gitBusyLabel = pullAfter ? "Discarding external updates & pulling…" : "Discarding external updates…";
        try {
          const res = await invoke<{
            discardedCount: number;
            pulled?: boolean;
            pullMessage?: string;
            pullError?: string;
          }>(
            "dbsync/git/discardExternal",
            { workspaceId: activeWorkspace!.id, pullAfter },
            120000,
          );
          if (pullAfter && res.pullError) {
            appendLog({ level: "warn", scope: "git:pull", message: res.pullError });
            showToast(`Discarded ${res.discardedCount} external file(s), but pull failed: ${res.pullError}`, "warn");
          } else if (pullAfter) {
            appendLog({ level: "ok", scope: "git:pull", message: res.pullMessage || "Pull complete" });
            showToast(`Discarded ${res.discardedCount} external file(s) & pulled latest!`);
          } else {
            showToast(`Discarded ${res.discardedCount} external DB update(s)`);
          }
          await refreshGitStatus(true);
        } catch (e) {
          showToast(String(e), "err");
        } finally {
          gitBusy = false;
          gitBusyLabel = "";
        }
      },
    };
  }

  function conflictTooltip(reason?: string): string {
    if (reason === "dropped_in_db") return "Conflict: dropped in DB while edited locally (kept local file)";
    if (reason === "renamed_file")
      return "Conflict: this trigger now lives in <table>__<trigger>.sql, but the old file has a local edit (kept). Deploy or discard the edit; the next sync then removes the old file.";
    if (reason === "added_in_both") return "Conflict: added both locally and in DB (kept local file)";
    return "Conflict: modified both in My Changeset and in DB (kept local file)";
  }

  async function handleCommit(pushAfter: boolean, forceGuard = false, forceExternal = false) {
    if (!activeWorkspace) return;
    if (repoStatus.staged.length === 0) {
      showToast("Stage at least one file before committing.", "warn");
      return;
    }
    if (!commitMessage.trim()) {
      showToast("Enter a commit message first.", "warn");
      return;
    }
    // Wait briefly if optimistic stage queue is still flushing to Git index.
    while (gitQueueRunning) {
      await new Promise((r) => setTimeout(r, 40));
    }
    const isBootstrap = repoStatus.hasHead === false;
    if (!isBootstrap && stagedExternalCount > 0 && !forceExternal) {
      confirmState = {
        open: true,
        title: "Commit includes External DB Updates",
        message: `${stagedExternalCount.toLocaleString()} staged file(s) came from External DB Updates (Sync Now), not your local DBX edits.\n\nOnly proceed if you intentionally want to commit those changes under your name.`,
        confirmLabel: "Commit Anyway",
        danger: true,
        action: () => {
          confirmState.open = false;
          void handleCommit(pushAfter, forceGuard, true);
        },
      };
      return;
    }
    if (branchGuard?.blocked && !branchGuard.warnOnly && !forceGuard) {
      confirmState = {
        open: true,
        title: "Branch-Env Guard Warning",
        message: `Workspace environment "${branchGuard.env}" is protected from committing/pushing directly to branch "${branchGuard.branch}" (rule "${branchGuard.pattern}").\n\nSwitch to a feature branch instead, or override deliberately.`,
        confirmLabel: "Override & Continue",
        danger: true,
        action: () => {
          confirmState.open = false;
          void handleCommit(pushAfter, true, forceExternal);
        },
      };
      return;
    }
    gitBusy = true;
    gitBusyLabel = `Committing ${repoStatus.staged.length.toLocaleString()} file(s)…`;
    appendLog({
      level: "step",
      scope: pushAfter ? "git:commit+push" : "git:commit",
      message: `${pushAfter ? "Committing & pushing" : "Committing"} ${repoStatus.staged.length} staged file(s)…`,
    });
    let committedOk = false;
    try {
      // Always commit and push as two separate RPCs so commit & packfile upload timeouts never stack.
      const res = await invoke<{ commit?: string; lockUpdated?: boolean }>(
        "dbsync/git/commit",
        {
          workspaceId: activeWorkspace.id,
          message: commitMessage,
          push: false,
          forceGuard,
        },
        150000,
      );
      committedOk = true;
      userEditedCommit = false;
      commitMessage = "";
      appendLog({
        level: "ok",
        scope: "git:commit",
        message: `${res?.commit || "Committed"}${res?.lockUpdated ? " (+ .dbsync.lock)" : ""}`,
      });

      if (pushAfter) {
        gitBusyLabel = "Pushing to remote…";
        const pushRes = await invoke<{ message?: string }>(
          "dbsync/git/push",
          {
            workspaceId: activeWorkspace.id,
            setUpstream: !repoStatus.upstream,
            forceGuard,
          },
          240000,
        );
        appendLog({
          level: "ok",
          scope: "git:push",
          message: pushRes?.message || "Pushed successfully",
        });
        showToast("Committed and pushed!");
      } else {
        showToast(res?.lockUpdated ? "Committed (+ .dbsync.lock)!" : "Committed!");
      }
      await refreshGitStatus(true);
    } catch (e) {
      const errLabel = committedOk ? `Committed, but push failed: ${e}` : String(e);
      appendLog({
        level: "err",
        scope: committedOk ? "git:push" : "git:commit",
        message: errLabel,
      });
      logOpen = true;
      showToast(errLabel, "err");
      await refreshGitStatus(true);
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  async function handleAISummarize() {
    if (!activeWorkspace) return;
    const targets = repoStatus.staged.length
      ? repoStatus.staged
      : mineUnstagedAll.length
        ? mineUnstagedAll
        : repoStatus.unstaged;
    if (targets.length === 0) return;
    gitBusy = true;
    gitBusyLabel = "Generating commit message with AI…";
    try {
      const sample = targets[0];
      const diffRes = await invoke<{ diff: string }>("dbsync/git/diff", {
        workspaceId: activeWorkspace.id,
        path: sample.path,
        staged: sample.staged,
        untracked: Boolean(sample.untracked),
      });
      const msg = await summarizeCommitWithAI(
        diffRes.diff || "",
        targets.map((t) => `${t.status} ${t.path}`),
      );
      if (msg) {
        commitMessage = msg;
        userEditedCommit = true;
        showToast("Generated commit message with DBX AI");
      }
    } catch (e) {
      appendLog({ level: "err", scope: "ai:summarize", message: String(e) });
      showToast(String(e), "err");
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  async function openBranchMenu() {
    if (!activeWorkspace) return;
    wsPickerOpen = false;
    branchMenuOpen = !branchMenuOpen;
    if (branchMenuOpen) {
      try {
        branches = await invoke<BranchInfo>("dbsync/git/branches", {
          workspaceId: activeWorkspace.id,
        });
      } catch (e) {
        showToast(String(e), "err");
      }
    }
  }

  async function handleCheckout(branch: string, createNew: boolean) {
    if (!activeWorkspace || !branch.trim()) return;
    gitBusy = true;
    gitBusyLabel = `Switching to ${branch.trim()}…`;
    try {
      await invoke("dbsync/git/checkout", {
        workspaceId: activeWorkspace.id,
        branch: branch.trim(),
        createNew,
      });
      branchMenuOpen = false;
      newBranchName = "";
      showToast(`Switched to branch ${branch.trim()}`);
      await refreshGitStatus(true);
    } catch (e) {
      appendLog({ level: "err", scope: "git:checkout", message: String(e) });
      showToast(String(e), "err");
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  async function handleGitRemoteOp(op: "fetch" | "pull" | "push", setUpstream = false) {
    if (!activeWorkspace) return;
    branchMenuOpen = false;
    gitBusy = true;
    gitBusyLabel = `${op[0].toUpperCase()}${op.slice(1)}ing${setUpstream ? " (-u)" : ""}…`;
    try {
      const params: Record<string, unknown> = { workspaceId: activeWorkspace.id };
      if (op === "push" && setUpstream) params.setUpstream = true;
      const res = await invoke<{ message?: string }>(`dbsync/git/${op}`, params, 180000);
      appendLog({ level: "ok", scope: `git:${op}`, message: res.message || `${op} completed` });
      showToast(res.message || `${op} completed`);
      await refreshGitStatus(true);
    } catch (e) {
      appendLog({ level: "err", scope: `git:${op}`, message: String(e) });
      logOpen = true;
      showToast(String(e), "err");
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  async function handleSettingsSaved(ws: WorkspaceMapping, cfg: TeamConfig) {
    const idx = workspaces.findIndex((w) => w.id === ws.id);
    if (idx >= 0) workspaces[idx] = ws;
    else workspaces = [...workspaces, ws];
    activeWorkspaceId = ws.id;
    teamConfig = cfg;
    showToast(`Saved workspace "${ws.name}"`);
    await selectWorkspace(ws.id);
  }
</script>

<div class={["app", resizing && "is-resizing"]}>
  <!-- Compact Single-Row IDE Topbar -->
  <header class="topbar">
    <div class="topbar-left">
      {#if workspaces.length > 0}
        <div class="ws-picker">
          <WorkspacePicker
            {workspaces}
            activeId={activeWorkspaceId}
            open={wsPickerOpen}
            onOpenChange={(next) => {
              wsPickerOpen = next;
              if (next) branchMenuOpen = false;
            }}
            onSelect={(id) => void selectWorkspace(id)}
          />
          <button
            class="btn btn-ghost btn-icon"
            type="button"
            title="Add new workspace"
            onclick={async () => {
              connections = await listConnections().catch(() => connections);
              editingWorkspace = null;
              settingsOpen = true;
            }}
          >
            <Icon name="plus" size={13} />
          </button>
        </div>
      {:else}
        <span class="brand-fallback"><Icon name="database" size={14} /> DB Git Sync</span>
      {/if}

      {#if activeWorkspace && repoStatus.isRepo}
        <div class="branch-wrap">
          <button
            class={["btn", "btn-ghost", "branch-btn", branchMenuOpen && "btn-active"]}
            type="button"
            onclick={openBranchMenu}
            title="Switch branch, fetch, pull, or push"
          >
            <Icon name="branch" size={13} />
            <span class="branch-name">{repoStatus.branch || "HEAD"}</span>
            {#if repoStatus.ahead > 0}<span class="ab-pill">↑{repoStatus.ahead}</span>{/if}
            {#if repoStatus.behind > 0}<span class="ab-pill behind">↓{repoStatus.behind}</span>{/if}
            <Icon name="chevron-down" size={11} />
          </button>

          {#if branchGuard?.blocked}
            <span
              class="guard-pill"
              title={`Branch-Env Guard: ${branchGuard.env} protected on ${branchGuard.branch}`}
            >
              <Icon name="shield" size={11} />
              <span>{branchGuard.env}</span>
            </span>
          {/if}

          {#if branchMenuOpen}
            <div class="branch-popover">
              <input
                class="input"
                placeholder="Filter branches…"
                bind:value={branchFilter}
              />
              <div class="branch-list">
                {#each filteredLocalBranches as b}
                  <button
                    type="button"
                    class={["branch-item", b === branches.current && "current"]}
                    onclick={() => handleCheckout(b, false)}
                  >
                    <span class="b-dot">{b === branches.current ? "●" : ""}</span>
                    <span class="b-label">{b}</span>
                  </button>
                {/each}
              </div>
              <div class="new-branch-row">
                <input
                  class="input flex1"
                  placeholder="new-branch-name"
                  bind:value={newBranchName}
                  onkeydown={(e) => {
                    if (e.key === "Enter" && newBranchName.trim()) {
                      void handleCheckout(newBranchName, true);
                    }
                  }}
                />
                <button
                  class="btn btn-primary"
                  type="button"
                  disabled={!newBranchName.trim() || gitBusy}
                  onclick={() => handleCheckout(newBranchName, true)}
                >
                  Create
                </button>
              </div>
              <div class="remote-row">
                <button
                  class="btn flex1"
                  type="button"
                  disabled={gitBusy || !repoStatus.hasRemote}
                  title={repoStatus.hasRemote ? "git fetch --prune" : "Configure a Git remote in Settings"}
                  onclick={() => handleGitRemoteOp("fetch")}
                >
                  <Icon name="refresh" size={12} /> Fetch
                </button>
                <button
                  class="btn flex1"
                  type="button"
                  disabled={gitBusy || !repoStatus.hasRemote}
                  title={repoStatus.hasRemote ? "git pull --ff-only" : "Configure a Git remote in Settings"}
                  onclick={() => handleGitRemoteOp("pull")}
                >
                  <Icon name="download" size={12} /> Pull
                </button>
                <button
                  class="btn flex1"
                  type="button"
                  disabled={gitBusy || !repoStatus.hasRemote}
                  title={repoStatus.hasRemote ? (repoStatus.upstream ? "git push" : "git push -u origin") : "Configure a Git remote in Settings"}
                  onclick={() => handleGitRemoteOp("push", !repoStatus.upstream)}
                >
                  <Icon name="upload" size={12} /> {repoStatus.hasRemote && !repoStatus.upstream ? "Push -u" : "Push"}
                </button>
              </div>
              <button
                class="remote-manage-btn"
                type="button"
                onclick={async () => {
                  branchMenuOpen = false;
                  connections = await listConnections().catch(() => connections);
                  editingWorkspace = activeWorkspace;
                  settingsOpen = true;
                }}
              >
                {repoStatus.hasRemote ? "Manage Git remotes…" : "No remote configured — Add remote…"}
              </button>
            </div>
          {/if}
        </div>
      {/if}
    </div>

    <div class="topbar-right">
      {#if activeWorkspace}
        <span
          class={["live-badge", realtimeActive ? "on" : "off"]}
          title={`${realtimeActive ? "Realtime DDL auto-sync active" : "Manual sync mode"} · Last sync: ${lastSyncedLabel}`}
        >
          <span class="live-dot"></span>
          <span>{realtimeActive ? "Live" : "Manual"}</span>
        </span>
      {/if}

      <button
        class="btn search-trigger"
        type="button"
        disabled={!activeWorkspace}
        onclick={() => (fuzzyOpen = true)}
        title="Fuzzy Find Object / SQL (Ctrl+K)"
      >
        <Icon name="search" size={13} />
        <span class="search-label">Search</span>
        <span class="kbd">Ctrl+K</span>
      </button>

      {#if syncing}
        <button
          class="btn btn-danger"
          type="button"
          onclick={() => (syncCancelRequested = true)}
        >
          <Icon name="x" size={13} />
          <span>Cancel</span>
        </button>
      {:else}
        <button
          class="btn btn-primary"
          type="button"
          disabled={!activeWorkspace}
          onclick={() => handleSyncNow(false)}
          title={`Sync DB → Local Git · Last sync: ${lastSyncedLabel}`}
        >
          <Icon name="sync" size={13} />
          <span>Sync Now</span>
        </button>
      {/if}

      <button
        class="btn"
        type="button"
        disabled={!activeWorkspace}
        onclick={() => (deployOpen = true)}
        title="Detect local Git → DB drift & generate migration SQL"
      >
        <Icon name="deploy" size={13} />
        <span>Deploy</span>
      </button>

      <span class="bar-sep"></span>

      <button
        class={["btn", "btn-ghost", "btn-icon", logOpen && "btn-active"]}
        type="button"
        onclick={() => (logOpen = !logOpen)}
        title={`Sync Logs (${logEntries.length})`}
      >
        <Icon name="terminal" size={14} />
      </button>

      <button
        class="btn btn-ghost btn-icon"
        type="button"
        title="Workspace Settings"
        onclick={async () => {
          connections = await listConnections().catch(() => connections);
          editingWorkspace = activeWorkspace;
          settingsOpen = true;
        }}
      >
        <Icon name="settings" size={14} />
      </button>
    </div>
  </header>

  <!-- Sleek Inline Progress Strip (replaces intrusive auto-opening Log Drawer) -->
  {#if syncing || (gitBusy && gitBusyLabel) || pendingOptimisticCount > 0}
    <div class="activity-strip">
      <div class="progress-track">
        <div
          class={["progress-fill", (!syncing || syncPercent === 0) && "indeterminate"]}
          style={syncing && syncPercent > 0 ? `width:${syncPercent}%` : ""}
        ></div>
      </div>
      <div class="activity-inner">
        <Icon name="refresh" size={11} class="spin" />
        <span class="activity-text">
          {#if syncing}
            {syncProgress || "Syncing database…"}
          {:else if gitBusy && gitBusyLabel}
            {gitBusyLabel}
          {:else}
            Syncing {pendingOptimisticCount} Git index change(s)…
          {/if}
        </span>
        {#if syncing && syncPercent > 0}
          <span class="activity-pct">{syncPercent}%</span>
        {/if}
        {#if syncing && !logOpen}
          <button class="activity-link" type="button" onclick={() => (logOpen = true)}>
            Logs
          </button>
        {/if}
      </div>
    </div>
  {/if}

  <!-- Optional slim dismissible banner when repo has synced objects but no .dbsync.lock yet -->
  {#if activeWorkspace && repoStatus.isRepo && lockfileInfo?.enabled && !lockfileInfo.exists && stateObjectCount > 0 && !dismissedLockBannerWs[activeWorkspace.id]}
    <div class="lock-banner">
      <span class="lock-banner-text">
        <Icon name="database" size={12} />
        <span>
          No <code>.dbsync.lock</code> in repo yet — generate from {stateObjectCount.toLocaleString()} synced object(s) so teammates can skip initial sync after <code>git pull</code>.
        </span>
      </span>
      <div class="lock-banner-actions">
        <button
          class="btn btn-xs btn-primary"
          type="button"
          disabled={lockGenerating || gitBusy}
          onclick={handleGenerateLockfile}
        >
          {lockGenerating ? "Generating…" : "Generate .dbsync.lock"}
        </button>
        <button
          class="btn btn-ghost btn-icon btn-xs"
          type="button"
          title="Dismiss"
          onclick={() => (dismissedLockBannerWs = { ...dismissedLockBannerWs, [activeWorkspace!.id]: true })}
        >
          <Icon name="x" size={11} />
        </button>
      </div>
    </div>
  {/if}

  {#if !ready}
    <div class="center-empty">
      <Icon name="refresh" size={18} class="spin" />
      <span>Connecting to DBX plugin host…</span>
    </div>
  {:else if !activeWorkspace}
    <div class="center-empty">
      <div class="empty-hero-icon"><Icon name="database" size={24} /></div>
      <h2>DB Git Sync</h2>
      <p>
        Link a PostgreSQL or Oracle connection in DBX to a local Git repository to track tables, views, procedures, functions, packages, indexes, triggers, sequences, and types automatically.
      </p>
      <button
        class="btn btn-primary"
        type="button"
        onclick={async () => {
          connections = await listConnections().catch(() => connections);
          editingWorkspace = null;
          settingsOpen = true;
        }}
      >
        <Icon name="plus" size={14} />
        <span>Configure First Workspace</span>
      </button>
    </div>
  {:else if !repoStatus.isRepo}
    <div class="center-empty">
      <div class="empty-hero-icon"><Icon name="branch" size={24} /></div>
      <h2>Not a Git repository yet</h2>
      <p><code>{activeWorkspace.repoPath}</code> has not been initialized with Git.</p>
      <button
        class="btn btn-primary"
        type="button"
        onclick={async () => {
          try {
            await invoke("dbsync/git/init", { repoPath: activeWorkspace!.repoPath });
            showToast("Initialized Git repository!");
            await refreshGitStatus(false);
          } catch (e) {
            showToast(String(e), "err");
          }
        }}
      >
        Initialize Git Here
      </button>
    </div>
  {:else}
    <!-- Resizable Split Source Control Workspace -->
    <div class="workspace" style="grid-template-columns: {leftPaneWidth}px 5px 1fr;">
      <aside class="left-pane">
        <!-- Compact Filter & View Toolbar -->
        <div class="filter-bar">
          <div class="filter-wrap">
            <Icon name="search" size={12} class="filter-icon" />
            <input
              bind:this={filterInputEl}
              class="input filter-input"
              placeholder="Filter changes (/)…"
              bind:value={changeFilter}
            />
            {#if changeFilter}
              <button
                class="clear-filter"
                type="button"
                onclick={() => (changeFilter = "")}
                title="Clear filter"
              >
                <Icon name="x" size={11} />
              </button>
            {/if}
          </div>

          <div class="view-toggle" role="group" aria-label="List mode">
            <button
              class={["vt-btn", viewMode === "flat" && "active"]}
              type="button"
              title="Flat object list"
              onclick={() => setViewMode("flat")}
            >
              <Icon name="list" size={13} />
            </button>
            <button
              class={["vt-btn", viewMode === "grouped" && "active"]}
              type="button"
              title="Group by schema & object type"
              onclick={() => setViewMode("grouped")}
            >
              <Icon name="layers" size={13} />
            </button>
          </div>

          <button
            class="btn btn-ghost btn-icon"
            type="button"
            onclick={() => refreshGitStatus(false)}
            title="Refresh Git status (r)"
          >
            <Icon name="refresh" size={13} class={gitBusy ? "spin" : ""} />
          </button>
        </div>

        <!-- Multi-select Batch Bar -->
        {#if selectedFileChanges.length > 1}
          <div class="multi-bar">
            <span class="multi-count">{selectedFileChanges.length} selected</span>
            <div class="multi-actions">
              {#if selectedUnstaged.length > 0}
                <button
                  class="btn btn-xs btn-primary"
                  type="button"
                  onclick={() => optimisticStage(selectedUnstaged.map((f) => f.path))}
                >
                  Stage ({selectedUnstaged.length})
                </button>
                <button
                  class="btn btn-xs btn-danger"
                  type="button"
                  onclick={() => confirmDiscardBatch(selectedUnstaged)}
                >
                  Discard
                </button>
              {/if}
              {#if selectedStaged.length > 0}
                <button
                  class="btn btn-xs"
                  type="button"
                  onclick={() => optimisticUnstage(selectedStaged.map((f) => f.path))}
                >
                  Unstage ({selectedStaged.length})
                </button>
              {/if}
              <button
                class="btn btn-ghost btn-icon btn-xs"
                type="button"
                title="Clear selection"
                onclick={() => (selectedKeys = {})}
              >
                <Icon name="x" size={12} />
              </button>
            </div>
          </div>
        {/if}

        <!-- Virtualized Changes List -->
        <div
          class="changes-scroll"
          bind:this={changesScrollEl}
          bind:clientHeight={changesViewportH}
          onscroll={(e) => (changesScrollTop = e.currentTarget.scrollTop)}
        >
          <div class="vlist-spacer" style="height:{changeRows.length * ROW_H}px">
            {#each visibleChangeRows as { row, top, parsed } (row.key)}
              {#if row.kind === "header"}
                <div
                  class={["group-header", "vrow", row.section === "external" && "ext-header"]}
                  style="transform:translateY({top}px)"
                >
                  {#if row.section === "staged"}
                    <span class="sec-title">
                      STAGED <span class="sec-cnt">{row.count.toLocaleString()}</span>
                    </span>
                    {#if repoStatus.staged.length > 0}
                      <button
                        class="mini-action"
                        type="button"
                        disabled={gitBusy}
                        onclick={() => bulkUnstage([])}
                      >
                        Unstage All
                      </button>
                    {/if}
                  {:else if row.section === "mine"}
                    <span class="sec-title">
                      MY CHANGESET <span class="sec-cnt">{row.count.toLocaleString()}</span>
                    </span>
                    {#if mineUnstagedAll.length > 0}
                      <button
                        class="mini-action"
                        type="button"
                        disabled={gitBusy}
                        onclick={() =>
                          bulkStage(
                            externalUnstagedAll.length === 0 ? [] : mineUnstagedAll.map((f) => f.path),
                          )}
                        title="Stage only My Changeset files (excludes External DB Updates)"
                      >
                        Stage All
                      </button>
                    {/if}
                  {:else}
                    <button
                      class="ext-toggle"
                      type="button"
                      onclick={() => {
                        userToggledExternal = true;
                        externalExpanded = !externalExpanded;
                      }}
                    >
                      <Icon name={externalExpanded ? "chevron-down" : "chevron-right"} size={12} />
                      <span>EXTERNAL DB</span>
                      <span class="sec-cnt ext">{row.count.toLocaleString()}</span>
                    </button>
                    <div class="ext-quick-actions">
                      <button
                        class="mini-action"
                        type="button"
                        disabled={gitBusy}
                        onclick={() =>
                          bulkStage(
                            mineUnstagedAll.length === 0 ? [] : externalUnstagedAll.map((f) => f.path),
                          )}
                        title="Deliberately stage External DB Updates"
                      >
                        Stage
                      </button>
                      <button
                        class="mini-action warn-action"
                        type="button"
                        disabled={gitBusy}
                        onclick={() => confirmDiscardExternal(false)}
                        title="Discard untouched External DB Updates (keeps My Changeset)"
                      >
                        Discard
                      </button>
                      {#if repoStatus.hasRemote}
                        <button
                          class="mini-action warn-action"
                          type="button"
                          disabled={gitBusy}
                          onclick={() => confirmDiscardExternal(true)}
                          title="Discard untouched External DB Updates and git pull"
                        >
                          &amp; Pull
                        </button>
                      {/if}
                    </div>
                  {/if}
                </div>
              {:else if row.kind === "subgroup"}
                <div class="subgroup-row vrow" style="transform:translateY({top}px)">
                  <button
                    type="button"
                    class="subgroup-toggle"
                    onclick={() =>
                      (collapsedGroups = { ...collapsedGroups, [row.key]: !row.collapsed })}
                  >
                    <Icon name={row.collapsed ? "chevron-right" : "chevron-down"} size={12} />
                    <Icon name="folder" size={12} />
                    <span class="sg-label">{row.label}</span>
                    <span class="sg-cnt">{row.paths.length}</span>
                  </button>
                  <button
                    type="button"
                    class="row-btn sg-act"
                    title={row.section === "staged" ? "Unstage group" : "Stage group"}
                    disabled={gitBusy}
                    onclick={() =>
                      row.section === "staged"
                        ? bulkUnstage(row.paths)
                        : bulkStage(row.paths)}
                  >
                    <Icon name={row.section === "staged" ? "minus" : "plus"} size={12} />
                  </button>
                </div>
              {:else if row.kind === "empty"}
                <div class="clean-msg vrow" style="transform:translateY({top}px)">{row.text}</div>
              {:else if parsed}
                <div
                  class={[
                    "file-row",
                    "vrow",
                    row.change.origin === "external" && "ext-row",
                    row.change.origin === "conflict" && "conflict-row",
                    ((viewerMode === "diff" &&
                      viewerStaged === row.change.staged &&
                      viewerPath === row.change.path) ||
                      Boolean(selectedKeys[row.key])) &&
                      "active",
                    cursorKey === row.key && "focused",
                  ]}
                  style="transform:translateY({top}px)"
                >
                  <button
                    class="file-main"
                    type="button"
                    onclick={(e) => handleFileRowClick(e, row.key, row.change)}
                    title={row.change.path}
                  >
                    <span class={["status-dot", row.change.status]}>{row.change.status}</span>
                    <span class="obj-name">{parsed.name}</span>
                    {#if viewMode === "flat"}
                      <span class="obj-dir">{parsed.dir}</span>
                    {/if}
                    {#if row.change.origin === "conflict"}
                      <span class="origin-tag conflict" title={conflictTooltip(row.change.conflictReason)}>
                        CONFLICT
                      </span>
                    {:else if row.change.origin === "mine_on_external"}
                      <span
                        class="origin-tag ext-plus"
                        title="Edited on top of an External DB Update"
                      >
                        EXT+
                      </span>
                    {:else if row.change.origin === "external" && row.change.staged}
                      <span class="origin-tag ext" title="Staged from External DB Updates">EXT</span>
                    {:else}
                      <span class={["type-chip", parsed.typeTone]}>{parsed.typeShort}</span>
                    {/if}
                  </button>

                  <div class="row-actions">
                    {#if row.change.staged}
                      <button
                        class="row-btn"
                        type="button"
                        title="Unstage (Space)"
                        disabled={gitBusy}
                        onclick={() => optimisticUnstage([row.change.path])}
                      >
                        <Icon name="minus" size={12} />
                      </button>
                    {:else}
                      <button
                        class="row-btn danger-hover"
                        type="button"
                        title="Discard changes"
                        disabled={gitBusy}
                        onclick={() => confirmDiscardBatch([row.change])}
                      >
                        <Icon name="undo" size={12} />
                      </button>
                      <button
                        class="row-btn"
                        type="button"
                        title="Stage (Space)"
                        disabled={gitBusy}
                        onclick={() => optimisticStage([row.change.path])}
                      >
                        <Icon name="plus" size={12} />
                      </button>
                    {/if}
                  </div>
                </div>
              {/if}
            {/each}
          </div>
        </div>

        <!-- Commit Box -->
        <div class="commit-box">
          {#if repoStatus.hasHead !== false && (stagedExternalCount > 0 || stagedEditedOnExternalCount > 0)}
            <div class="commit-warn">
              <Icon name="alert" size={12} />
              <span>
                {#if stagedExternalCount > 0}{stagedExternalCount} staged External{/if}
                {#if stagedExternalCount > 0 && stagedEditedOnExternalCount > 0} · {/if}
                {#if stagedEditedOnExternalCount > 0}{stagedEditedOnExternalCount} EXT+{/if}
              </span>
            </div>
          {/if}
          <textarea
            class="textarea commit-input"
            rows="2"
            placeholder="Commit message… (Ctrl+Enter to commit)"
            bind:value={commitMessage}
            oninput={() => (userEditedCommit = true)}
            onkeydown={(e) => {
              if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
                e.preventDefault();
                void handleCommit(e.shiftKey);
              }
            }}
          ></textarea>
          <div class="commit-actions">
            {#if capabilities.aiCompletion}
              <button
                class="btn btn-ghost btn-xs ai-btn"
                type="button"
                disabled={gitBusy || (repoStatus.staged.length === 0 && repoStatus.unstaged.length === 0)}
                onclick={handleAISummarize}
                title="Generate commit message with DBX AI"
              >
                <Icon name="sparkles" size={12} />
                <span>AI</span>
              </button>
            {/if}
            <div class="commit-btns">
              <button
                class="btn"
                type="button"
                disabled={gitBusy || repoStatus.staged.length === 0 || !commitMessage.trim()}
                onclick={() => handleCommit(false)}
                title="Commit staged files (Ctrl+Enter)"
              >
                <Icon name="git-commit" size={13} />
                <span>Commit</span>
              </button>
              <button
                class="btn btn-primary"
                type="button"
                disabled={gitBusy || repoStatus.staged.length === 0 || !commitMessage.trim()}
                onclick={() => handleCommit(true)}
                title="Commit & Push (Ctrl+Shift+Enter)"
              >
                <Icon name="upload" size={12} />
                <span>Commit &amp; Push</span>
              </button>
            </div>
          </div>
        </div>
      </aside>

      <!-- Resizable Drag Splitter -->
      <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
      <div
        class="splitter"
        role="separator"
        aria-orientation="vertical"
        aria-label="Resize changes panel"
        onmousedown={startResize}
      ></div>

      <main class="right-pane">
        <DiffViewer
          path={viewerPath}
          mode={viewerMode}
          staged={viewerStaged}
          content={viewerContent}
          loading={viewerLoading}
          canStageAction={Boolean(activeViewerChange)}
          onStageToggle={() => {
            if (!activeViewerChange) return;
            if (activeViewerChange.staged) optimisticUnstage([activeViewerChange.path]);
            else optimisticStage([activeViewerChange.path]);
          }}
          onDiscard={() => {
            if (activeViewerChange && !activeViewerChange.staged) {
              confirmDiscardBatch([activeViewerChange]);
            }
          }}
          onCopy={(text) => copyText(text, "Copied SQL to clipboard")}
        />
      </main>
    </div>
  {/if}

  <!-- Opt-in Collapsible Log Drawer -->
  {#if logOpen}
    <section class="log-drawer">
      <header class="log-header">
        <span class="log-title">
          <Icon name="terminal" size={12} />
          <span>Sync Log ({logEntries.length})</span>
          {#if syncing && syncProgress}
            <span class="log-live">· {syncProgress}</span>
          {/if}
        </span>
        <div class="log-actions">
          <button class="mini-action" type="button" onclick={copyLogs} disabled={logEntries.length === 0}>
            Copy
          </button>
          <button class="mini-action" type="button" onclick={() => (logEntries = [])} disabled={logEntries.length === 0}>
            Clear
          </button>
          <button class="btn btn-ghost btn-icon btn-xs" type="button" onclick={() => (logOpen = false)} title="Hide logs">
            <Icon name="x" size={12} />
          </button>
        </div>
      </header>
      <div class="log-body" bind:this={logContainer}>
        {#if logEntries.length === 0}
          <div class="log-empty">No logs yet. Click "Sync Now" to stream step-by-step telemetry.</div>
        {:else}
          {#each logEntries as l (l.id)}
            <div class={["log-line", l.level]}>
              <span class="log-ts">{l.ts}</span>
              <span class={["log-lvl", l.level]}>{l.level.toUpperCase()}</span>
              <span class="log-scope">[{l.scope}]</span>
              <span class="log-msg">{l.message}</span>
              {#if l.elapsedMs != null}
                <span class="log-ms">{l.elapsedMs}ms</span>
              {/if}
            </div>
          {/each}
        {/if}
      </div>
    </section>
  {/if}

  <!-- Floating Non-Shifting Toast -->
  {#if toastMsg}
    <div class={["toast", toastKind]} role="status">
      <Icon name={toastKind === "err" ? "alert" : toastKind === "warn" ? "alert" : "check"} size={13} />
      <span>{toastMsg}</span>
      <button class="toast-close" type="button" onclick={() => (toastMsg = "")} title="Dismiss">
        <Icon name="x" size={11} />
      </button>
    </div>
  {/if}
</div>

<FuzzyFinder
  open={fuzzyOpen}
  workspaceId={activeWorkspaceId}
  onClose={() => (fuzzyOpen = false)}
  onSelectPath={openFilePreview}
  onToast={showToast}
/>

<DeployModal
  open={deployOpen}
  workspace={activeWorkspace}
  onClose={() => (deployOpen = false)}
  onToast={showToast}
  onVerifyResync={() => handleSyncNow(false)}
/>

<SettingsModal
  open={settingsOpen}
  {connections}
  workspace={editingWorkspace}
  onClose={() => (settingsOpen = false)}
  onSaved={handleSettingsSaved}
  onGitChanged={() => refreshGitStatus(true)}
  onDeleted={async (deletedId) => {
    workspaceCache.delete(deletedId);
    workspaces = workspaces.filter((w) => w.id !== deletedId);
    if (activeWorkspaceId === deletedId) {
      activeWorkspaceId = workspaces[0]?.id || "";
      if (activeWorkspaceId) await selectWorkspace(activeWorkspaceId);
      else teamConfig = null;
    }
    showToast("Workspace removed");
  }}
/>

<ConfirmDialog
  open={confirmState.open}
  title={confirmState.title}
  message={confirmState.message}
  confirmLabel={confirmState.confirmLabel}
  danger={confirmState.danger}
  onConfirm={() => confirmState.action?.()}
  onCancel={() => (confirmState.open = false)}
/>

<style>
  .app {
    height: 100vh;
    display: flex;
    flex-direction: column;
    position: relative;
    background: var(--bg);
    color: var(--fg);
  }
  .app.is-resizing {
    user-select: none;
    cursor: col-resize;
  }

  /* Single-row compact IDE topbar */
  .topbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    height: 40px;
    padding: 0 10px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .topbar-left,
  .topbar-right {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
  }
  .ws-picker {
    display: flex;
    align-items: center;
    gap: 4px;
    min-width: 0;
  }
  .brand-fallback {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-weight: 600;
    font-size: 12.5px;
  }
  .branch-wrap {
    position: relative;
    display: flex;
    align-items: center;
    gap: 5px;
  }
  .branch-btn {
    font-family: var(--font-mono);
    font-size: 11.5px;
    padding: 0 7px;
  }
  .btn-active {
    background: var(--surface-3);
    color: var(--fg);
  }
  .branch-name {
    max-width: 140px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .ab-pill {
    font-size: 10px;
    padding: 1px 4px;
    border-radius: 3px;
    background: var(--accent-soft);
    color: var(--accent-fg);
    font-variant-numeric: tabular-nums;
  }
  .ab-pill.behind {
    background: var(--warn-soft);
    color: var(--warn);
  }
  .guard-pill {
    display: inline-flex;
    align-items: center;
    gap: 3px;
    font-size: 10px;
    font-weight: 600;
    padding: 2px 6px;
    border-radius: 999px;
    background: var(--warn-soft);
    color: var(--warn);
    cursor: help;
  }
  .branch-popover {
    position: absolute;
    top: calc(100% + 5px);
    left: 0;
    width: 280px;
    padding: 8px;
    z-index: 60;
    border-radius: var(--radius-lg);
    display: flex;
    flex-direction: column;
    gap: 7px;
    background: var(--surface-elevated);
    box-shadow: var(--shadow-popover);
  }
  .branch-list {
    max-height: 170px;
    overflow: auto;
    display: flex;
    flex-direction: column;
    gap: 1px;
  }
  .branch-item {
    border: 0;
    background: transparent;
    color: var(--fg);
    text-align: left;
    padding: 5px 7px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    font-size: 11.5px;
    font-family: var(--font-mono);
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .branch-item:hover {
    background: var(--surface-2);
  }
  .branch-item.current {
    background: var(--accent-soft);
    color: var(--accent-fg);
  }
  .b-dot {
    width: 10px;
    font-size: 9px;
    text-align: center;
  }
  .b-label {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .new-branch-row,
  .remote-row {
    display: flex;
    gap: 5px;
  }
  .flex1 {
    flex: 1;
    min-width: 0;
  }
  .remote-manage-btn {
    border: 0;
    background: transparent;
    color: var(--accent-fg);
    font-family: inherit;
    font-size: 11px;
    cursor: pointer;
    padding: 3px 0 1px;
    text-align: center;
  }
  .remote-manage-btn:hover {
    text-decoration: underline;
  }

  .live-badge {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: 11px;
    font-weight: 500;
    padding: 0 8px;
    height: 22px;
    border-radius: 999px;
    cursor: help;
    flex-shrink: 0;
  }
  .live-badge.on {
    background: var(--ok-soft);
    color: var(--ok);
  }
  .live-badge.off {
    background: var(--surface-2);
    color: var(--fg-muted);
  }
  .live-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: currentColor;
  }
  .search-trigger {
    color: var(--fg-muted);
    background: var(--surface-1);
    padding: 0 7px;
  }
  .search-trigger:hover:not(:disabled) {
    color: var(--fg);
  }
  .search-label {
    margin-right: 4px;
  }
  .bar-sep {
    width: 1px;
    height: 18px;
    background: var(--border);
    margin: 0 1px;
  }

  /* Sleek Inline Activity / Progress Strip */
  .activity-strip {
    flex-shrink: 0;
    background: var(--surface-1);
    border-bottom: 1px solid var(--border);
  }
  .progress-track {
    height: 2px;
    width: 100%;
    background: var(--surface-2);
    overflow: hidden;
  }
  .progress-fill {
    height: 100%;
    background: var(--accent);
    transition: width 180ms ease;
  }
  .progress-fill.indeterminate {
    width: 35%;
    animation: dbsync-slide 1.1s ease-in-out infinite;
  }
  @keyframes dbsync-slide {
    0% { transform: translateX(-100%); }
    100% { transform: translateX(320%); }
  }
  .activity-inner {
    display: flex;
    align-items: center;
    gap: 7px;
    height: 24px;
    padding: 0 10px;
    font-size: 11px;
    color: var(--accent-fg);
  }
  .activity-text {
    flex: 1;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .activity-pct {
    font-family: var(--font-mono);
    font-size: 10.5px;
    font-variant-numeric: tabular-nums;
    color: var(--fg-muted);
  }
  .activity-link {
    border: 0;
    background: transparent;
    color: var(--accent-fg);
    font-family: inherit;
    font-size: 11px;
    cursor: pointer;
    padding: 0 2px;
    text-decoration: underline;
  }

  .lock-banner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 5px 12px;
    background: var(--accent-soft);
    border-bottom: 1px solid var(--accent-border);
    font-size: 11.5px;
    color: var(--fg);
    flex-shrink: 0;
  }
  .lock-banner-text {
    display: inline-flex;
    align-items: center;
    gap: 7px;
    min-width: 0;
  }
  .lock-banner-text code {
    font-family: var(--font-mono);
    font-size: 10.5px;
  }
  .lock-banner-actions {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
  }

  /* Empty / Welcome states */
  .center-empty {
    flex: 1;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    text-align: center;
    gap: 10px;
    padding: 32px;
    color: var(--fg-muted);
  }
  .empty-hero-icon {
    width: 48px;
    height: 48px;
    border-radius: 12px;
    background: var(--surface-2);
    border: 1px solid var(--border);
    color: var(--accent-fg);
    display: flex;
    align-items: center;
    justify-content: center;
  }
  .center-empty h2 {
    margin: 0;
    font-size: 16px;
    color: var(--fg);
  }
  .center-empty p {
    margin: 0;
    max-width: 460px;
    font-size: 12.5px;
    line-height: 1.55;
  }

  /* Resizable Split Workspace */
  .workspace {
    flex: 1;
    display: grid;
    min-height: 0;
  }
  .splitter {
    cursor: col-resize;
    position: relative;
    background: transparent;
  }
  .splitter::after {
    content: "";
    position: absolute;
    top: 0;
    bottom: 0;
    left: 2px;
    width: 1px;
    background: var(--border);
    transition: background 120ms ease, width 120ms ease;
  }
  .splitter:hover::after,
  .app.is-resizing .splitter::after {
    width: 2px;
    left: 1.5px;
    background: var(--accent);
  }

  .left-pane {
    display: flex;
    flex-direction: column;
    min-height: 0;
    min-width: 0;
    background: var(--surface-1);
  }
  .filter-bar {
    display: flex;
    align-items: center;
    gap: 5px;
    padding: 7px 8px;
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
  }
  .filter-wrap {
    position: relative;
    flex: 1;
    min-width: 0;
    display: flex;
    align-items: center;
  }
  :global(.filter-icon) {
    position: absolute;
    left: 7px;
    color: var(--fg-subtle);
    pointer-events: none;
  }
  .filter-input {
    width: 100%;
    padding-left: 24px;
    padding-right: 22px;
  }
  .clear-filter {
    position: absolute;
    right: 4px;
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    cursor: pointer;
    width: 18px;
    height: 18px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    border-radius: 3px;
  }
  .clear-filter:hover {
    background: var(--surface-2);
    color: var(--fg);
  }
  .view-toggle {
    display: inline-flex;
    border: 1px solid var(--border);
    border-radius: var(--radius-md);
    overflow: hidden;
    background: var(--bg);
    flex-shrink: 0;
  }
  .vt-btn {
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    width: 24px;
    height: 24px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    cursor: pointer;
  }
  .vt-btn.active {
    background: var(--accent-soft);
    color: var(--accent-fg);
  }

  .multi-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 6px;
    padding: 5px 8px;
    background: var(--accent-soft);
    border-bottom: 1px solid var(--accent-border);
    font-size: 11px;
    flex-shrink: 0;
  }
  .multi-count {
    font-weight: 600;
    color: var(--accent-fg);
  }
  .multi-actions {
    display: flex;
    align-items: center;
    gap: 4px;
  }

  .changes-scroll {
    flex: 1;
    overflow: auto;
    min-height: 0;
    position: relative;
  }
  .vlist-spacer {
    position: relative;
    width: 100%;
  }
  .vrow {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 30px;
  }
  .group-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 6px;
    padding: 0 10px;
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.05em;
    color: var(--fg-muted);
    background: var(--surface-1);
    border-bottom: 1px solid var(--border);
  }
  .group-header.ext-header {
    background: color-mix(in srgb, var(--warn) 7%, var(--surface-1));
    color: var(--fg);
  }
  .sec-title {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .sec-cnt {
    font-family: var(--font-mono);
    font-size: 10px;
    font-weight: 600;
    padding: 0 5px;
    border-radius: 999px;
    background: var(--surface-2);
    color: var(--fg-muted);
    font-variant-numeric: tabular-nums;
  }
  .sec-cnt.ext {
    background: var(--warn-soft);
    color: var(--warn);
  }
  .ext-toggle {
    border: 0;
    background: transparent;
    color: inherit;
    font: inherit;
    letter-spacing: inherit;
    cursor: pointer;
    padding: 0;
    display: inline-flex;
    align-items: center;
    gap: 4px;
  }
  .ext-quick-actions {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .mini-action {
    border: 0;
    background: transparent;
    color: var(--accent-fg);
    cursor: pointer;
    font-family: inherit;
    font-size: 11px;
    font-weight: 500;
    padding: 0;
    letter-spacing: 0;
  }
  .mini-action:hover:not(:disabled) {
    text-decoration: underline;
  }
  .mini-action:disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }
  .warn-action {
    color: var(--warn);
  }

  .subgroup-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 0 6px 0 8px;
    color: var(--fg-muted);
    background: color-mix(in srgb, var(--fg) 2%, transparent);
  }
  .subgroup-row:hover {
    background: var(--surface-2);
    color: var(--fg);
  }
  .subgroup-toggle {
    flex: 1;
    min-width: 0;
    border: 0;
    background: transparent;
    color: inherit;
    font-family: var(--font-mono);
    font-size: 11px;
    display: flex;
    align-items: center;
    gap: 5px;
    cursor: pointer;
    text-align: left;
    padding: 0;
  }
  .sg-label {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .sg-cnt {
    font-size: 10px;
    color: var(--fg-subtle);
    font-variant-numeric: tabular-nums;
  }
  .sg-act {
    opacity: 0;
  }
  .subgroup-row:hover .sg-act {
    opacity: 0.85;
  }

  .file-row {
    display: flex;
    align-items: center;
    padding: 0 6px 0 8px;
    gap: 3px;
    border-left: 2px solid transparent;
  }
  .file-row:hover {
    background: var(--surface-2);
  }
  .file-row.active {
    background: var(--accent-soft);
  }
  .file-row.focused {
    border-left-color: var(--accent);
  }
  .file-row.ext-row {
    opacity: 0.82;
  }
  .file-row.conflict-row {
    background: var(--danger-soft);
  }
  .file-main {
    flex: 1;
    min-width: 0;
    height: 100%;
    border: 0;
    background: transparent;
    color: var(--fg);
    display: flex;
    align-items: center;
    gap: 6px;
    text-align: left;
    padding: 0 2px;
    cursor: pointer;
    font-family: inherit;
  }
  .status-dot {
    font-family: var(--font-mono);
    font-size: 11px;
    font-weight: 700;
    width: 13px;
    text-align: center;
    flex-shrink: 0;
  }
  .status-dot.A,
  .status-dot.U {
    color: var(--ok);
  }
  .status-dot.M {
    color: var(--warn);
  }
  .status-dot.D {
    color: var(--danger);
  }
  .obj-name {
    font-family: var(--font-mono);
    font-size: 11.5px;
    font-weight: 600;
    color: var(--fg);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    flex-shrink: 1;
  }
  .obj-dir {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-subtle);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    flex: 1;
    min-width: 0;
  }
  .origin-tag {
    font-size: 9px;
    font-weight: 700;
    padding: 1px 4px;
    border-radius: 3px;
    flex-shrink: 0;
    letter-spacing: 0.02em;
  }
  .origin-tag.ext { background: var(--warn-soft); color: var(--warn); }
  .origin-tag.ext-plus { background: var(--warn-soft); color: var(--warn); }
  .origin-tag.conflict { background: var(--danger-soft); color: var(--danger); }

  .row-actions {
    display: flex;
    align-items: center;
    gap: 1px;
    opacity: 0;
    transition: opacity 80ms ease;
    flex-shrink: 0;
  }
  .file-row:hover .row-actions,
  .file-row.active .row-actions,
  .file-row.focused .row-actions {
    opacity: 1;
  }
  .row-btn {
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    cursor: pointer;
    width: 22px;
    height: 22px;
    border-radius: 4px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }
  .row-btn:hover:not(:disabled) {
    background: var(--surface-3);
    color: var(--fg);
  }
  .row-btn.danger-hover:hover:not(:disabled) {
    color: var(--danger);
  }
  .clean-msg {
    display: flex;
    align-items: center;
    justify-content: center;
    padding: 0 12px;
    font-size: 11.5px;
    color: var(--fg-subtle);
  }

  /* Commit Box */
  .commit-box {
    border-top: 1px solid var(--border);
    padding: 8px;
    display: flex;
    flex-direction: column;
    gap: 7px;
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .commit-warn {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 11px;
    padding: 4px 8px;
    border-radius: var(--radius-sm);
    background: var(--warn-soft);
    color: var(--warn);
  }
  .commit-input {
    width: 100%;
    resize: vertical;
    min-height: 50px;
    font-size: 12px;
  }
  .commit-actions {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 6px;
  }
  .commit-btns {
    display: flex;
    align-items: center;
    gap: 5px;
    margin-left: auto;
  }
  .ai-btn {
    color: var(--purple);
  }

  .right-pane {
    min-width: 0;
    min-height: 0;
  }

  /* Opt-in Log Drawer */
  .log-drawer {
    height: 175px;
    flex-shrink: 0;
    border-top: 1px solid var(--border-strong);
    background: var(--surface-1);
    display: flex;
    flex-direction: column;
    font-family: var(--font-mono);
    font-size: 11px;
  }
  .log-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    height: 28px;
    padding: 0 10px;
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
  }
  .log-title {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-weight: 600;
    font-family: var(--font-sans);
    font-size: 11px;
  }
  .log-live {
    font-weight: 400;
    color: var(--fg-muted);
  }
  .log-actions {
    display: flex;
    align-items: center;
    gap: 10px;
  }
  .log-body {
    flex: 1;
    overflow: auto;
    padding: 4px 10px;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .log-empty {
    color: var(--fg-subtle);
    padding: 12px 0;
    font-family: var(--font-sans);
  }
  .log-line {
    display: flex;
    gap: 6px;
    align-items: baseline;
    white-space: pre-wrap;
    word-break: break-word;
  }
  .log-ts { color: var(--fg-subtle); flex-shrink: 0; }
  .log-lvl { font-weight: 700; width: 38px; flex-shrink: 0; }
  .log-lvl.info { color: var(--accent-fg); }
  .log-lvl.step { color: var(--purple); }
  .log-lvl.ok { color: var(--ok); }
  .log-lvl.warn { color: var(--warn); }
  .log-lvl.err { color: var(--danger); }
  .log-scope { color: var(--fg-muted); flex-shrink: 0; }
  .log-msg { flex: 1; }
  .log-ms { color: var(--ok); flex-shrink: 0; }

  /* Floating Toast */
  .toast {
    position: fixed;
    right: 14px;
    bottom: 14px;
    z-index: 99;
    display: inline-flex;
    align-items: center;
    gap: 7px;
    max-width: min(460px, 90vw);
    padding: 7px 10px;
    border-radius: var(--radius-md);
    font-size: 12px;
    font-weight: 500;
    background: var(--surface-elevated);
    box-shadow: var(--shadow-popover);
    border-left: 3px solid var(--ok);
  }
  .toast.ok { border-left-color: var(--ok); }
  .toast.warn { border-left-color: var(--warn); }
  .toast.err { border-left-color: var(--danger); }
  .toast-close {
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    cursor: pointer;
    display: inline-flex;
    padding: 2px;
  }
</style>
