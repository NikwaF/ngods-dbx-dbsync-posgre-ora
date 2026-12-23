<script lang="ts">
  import ConfirmDialog from "./lib/ConfirmDialog.svelte";
  import DeployModal from "./lib/DeployModal.svelte";
  import DiffViewer from "./lib/DiffViewer.svelte";
  import FuzzyFinder from "./lib/FuzzyFinder.svelte";
  import SettingsModal from "./lib/SettingsModal.svelte";
  import {
    invoke,
    listConnections,
    runHostSync,
    runTargetedSync,
    summarizeCommitWithAI,
    type BranchGuardState,
    type BranchInfo,
    type FileChange,
    type GitStatusResponse,
    type PendingDDLEvent,
    type RepoStatus,
    type SyncLogEntry,
    type TeamConfig,
    type WorkspaceMapping,
  } from "./lib/api";
  import type { DbxCapabilities, DbxConnectionSummary } from "./lib/dbx";

  let ready = $state(false);
  let capabilities = $state<DbxCapabilities>({});
  let connections = $state<DbxConnectionSummary[]>([]);
  let workspaces = $state<WorkspaceMapping[]>([]);
  let activeWorkspaceId = $state("");
  let teamConfig = $state<TeamConfig | null>(null);

  // Sync status & verbose log
  let syncing = $state(false);
  let syncCancelRequested = $state(false);
  let syncProgress = $state("");
  let lastSyncedLabel = $state("Never synced");
  let toastMsg = $state("");
  let toastKind = $state<"ok" | "err" | "warn">("ok");
  let logOpen = $state(false);
  let logEntries = $state<SyncLogEntry[]>([]);
  let logSeq = 1;
  let logContainer = $state<HTMLDivElement | null>(null);
  let realtimeQueue: PendingDDLEvent[] = [];
  const seenHostObsIds = new Set<number>();
  let realtimeActive = $derived(Boolean(capabilities.observations));

  function appendLog(entry: Omit<SyncLogEntry, "id" | "ts">) {
    const now = new Date();
    const ts = `${now.toTimeString().slice(0, 8)}.${String(now.getMilliseconds()).padStart(3, "0")}`;
    logEntries = [...logEntries.slice(-299), { id: logSeq++, ts, ...entry }];
    queueMicrotask(() => {
      if (logContainer) logContainer.scrollTop = logContainer.scrollHeight;
    });
  }

  async function copyLogs() {
    const text = logEntries
      .map(
        (l) =>
          `[${l.ts}] [${l.level.toUpperCase()}] [${l.scope}] ${l.message}${l.elapsedMs != null ? ` (${l.elapsedMs}ms)` : ""}`,
      )
      .join("\n");
    try {
      const api = window.dbxPlugin as unknown as { copy?: (t: string) => Promise<void> };
      if (api.copy) {
        await api.copy(text);
        showToast("Copied sync log to clipboard");
      } else {
        await navigator.clipboard.writeText(text);
        showToast("Copied sync log to clipboard");
      }
    } catch (e) {
      showToast(`Copy failed: ${e}`, "err");
    }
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
  let gitBusy = $state(false);
  let gitBusyLabel = $state("");
  let changesScrollTop = $state(0);
  let changesViewportH = $state(420);

  // Branch popover
  let branchMenuOpen = $state(false);
  let branches = $state<BranchInfo>({ current: "", local: [], remote: [] });
  let branchFilter = $state("");
  let newBranchName = $state("");

  // Viewer (lazy diff or file preview)
  let viewerPath = $state("");
  let viewerMode = $state<"diff" | "file">("diff");
  let viewerStaged = $state(false);
  let viewerContent = $state("");
  let viewerLoading = $state(false);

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
    | { kind: "ext-bar"; key: string; count: number }
    | { kind: "file"; key: string; change: FileChange }
    | { kind: "empty"; key: string; text: string };

  const ROW_H = 28;
  const OVERSCAN = 12;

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

  let externalExpanded = $state(true);

  const changeRows = $derived.by<ChangeRow[]>(() => {
    const rows: ChangeRow[] = [
      { kind: "header", key: "h:staged", section: "staged", count: filteredStaged.length },
    ];
    for (const ch of filteredStaged) {
      rows.push({ kind: "file", key: `s:${ch.path}`, change: ch });
    }
    rows.push({ kind: "header", key: "h:mine", section: "mine", count: filteredMine.length });
    if (filteredMine.length === 0) {
      if (filteredStaged.length === 0 && filteredExternal.length === 0) {
        rows.push({
          kind: "empty",
          key: "empty:clean",
          text: changeFilter.trim()
            ? "No changed files match filter."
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
      for (const ch of filteredMine) {
        rows.push({ kind: "file", key: `u:${ch.path}`, change: ch });
      }
    }
    if (filteredExternal.length > 0 || externalUnstagedAll.length > 0) {
      rows.push({ kind: "header", key: "h:external", section: "external", count: filteredExternal.length });
      if (externalExpanded) {
        rows.push({ kind: "ext-bar", key: "bar:external", count: externalUnstagedAll.length });
        for (const ch of filteredExternal) {
          rows.push({ kind: "file", key: `e:${ch.path}`, change: ch });
        }
      }
    }
    return rows;
  });

  const vStart = $derived(Math.max(0, Math.floor(changesScrollTop / ROW_H) - OVERSCAN));
  const vEnd = $derived(
    Math.min(changeRows.length, Math.ceil((changesScrollTop + changesViewportH) / ROW_H) + OVERSCAN),
  );
  const visibleChangeRows = $derived(
    changeRows.slice(vStart, vEnd).map((row, i) => ({ row, top: (vStart + i) * ROW_H })),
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
    toastTimer = setTimeout(() => (toastMsg = ""), kind === "err" ? 10000 : 4500);
  }

  // Global shortcuts: Ctrl+K / Ctrl+P for Fuzzy Finder
  $effect(() => {
    function onKeydown(e: KeyboardEvent) {
      if ((e.ctrlKey || e.metaKey) && (e.key.toLowerCase() === "k" || e.key.toLowerCase() === "p")) {
        e.preventDefault();
        if (activeWorkspace) fuzzyOpen = true;
      } else if (e.key === "Escape") {
        branchMenuOpen = false;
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

  // Initialize DBX Plugin Host & Sidecar listener
  $effect(() => {
    const api = window.dbxPlugin;
    if (!api) {
      showToast("window.dbxPlugin unavailable — open inside DBX or dbx-plugin dev.", "err");
      return;
    }

    let offEvent: (() => void) | undefined;
    let offHostEvent: (() => void) | undefined;
    let offCtx: (() => void) | undefined;

    api.ready.then(async (ctx) => {
      ready = true;
      capabilities = api.capabilities || {};
      connections = await listConnections().catch(() => []);
      await loadWorkspaces(ctx);

      offCtx = api.onContext(async (nextCtx) => {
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
          // Prefer per-statement events over batch summaries containing multiple statements.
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
    viewerPath = "";
    viewerContent = "";
    const ws = workspaces.find((w) => w.id === id);
    if (!ws) return;
    try {
      const cfgRes = await invoke<{ config: TeamConfig }>("dbsync/config/get", {
        repoPath: ws.repoPath,
        dialect: ws.dialect,
      });
      teamConfig = cfgRes.config;
    } catch (e) {
      showToast(String(e), "err");
    }
    try {
      const sum = await invoke<{ lastSyncedMs: number; objectCount: number }>(
        "dbsync/state/summary",
        { workspaceId: id },
      );
      lastSyncedLabel = sum.lastSyncedMs
        ? `${new Date(sum.lastSyncedMs).toLocaleTimeString()} (${sum.objectCount.toLocaleString()} objs)`
        : "Never synced";
    } catch {
      lastSyncedLabel = "Never synced";
    }
    await refreshGitStatus();
  }

  async function refreshGitStatus() {
    if (!activeWorkspace) return;
    const showBusy = !gitBusy;
    if (showBusy) {
      gitBusy = true;
      gitBusyLabel = "Scanning Git status…";
    }
    try {
      const res = await invoke<GitStatusResponse>("dbsync/git/status", {
        workspaceId: activeWorkspace.id,
      }, 60000);
      repoStatus = res.status;
      branchGuard = res.branchGuard || null;
      if (!userEditedCommit && res.suggestedCommit) {
        commitMessage = res.suggestedCommit;
      }
    } catch (e) {
      appendLog({ level: "err", scope: "git:status", message: String(e) });
      showToast(String(e), "err");
    } finally {
      if (showBusy) {
        gitBusy = false;
        gitBusyLabel = "";
      }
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

  async function handleRealtimeDDL(
    ws: WorkspaceMapping,
    cfg: TeamConfig,
    events: PendingDDLEvent[],
  ) {
    syncing = true;
    syncProgress = "DDL detected — syncing…";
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
      if (total > 0) {
        showToast(`Auto-synced ${total} object(s) in ${rep.durationMs}ms`);
        await refreshGitStatus();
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
      if (realtimeQueue.length > 0 && activeWorkspace && teamConfig) {
        const nextBatch = realtimeQueue;
        realtimeQueue = [];
        void handleRealtimeDDL(activeWorkspace, teamConfig, nextBatch);
      }
    }
  }

  async function handleSyncNow(silent = false) {
    if (!activeWorkspace || !teamConfig || syncing) return;
    syncing = true;
    syncCancelRequested = false;
    syncProgress = "Starting sync…";
    if (!silent) logOpen = true;
    try {
      const rep = await runHostSync(activeWorkspace, teamConfig, {
        onProgress: (m) => (syncProgress = m),
        onLog: appendLog,
        isCancelled: () => syncCancelRequested,
      });
      lastSyncedLabel = new Date().toLocaleTimeString();
      const parts = [
        rep.added.length ? `+${rep.added.length}` : "",
        rep.updated.length ? `~${rep.updated.length}` : "",
        rep.deleted.length ? `-${rep.deleted.length}` : "",
        rep.conflicts?.length ? `⚠${rep.conflicts.length} conflict` : "",
      ].filter(Boolean);
      if (rep.conflicts?.length) {
        appendLog({
          level: "warn",
          scope: `${activeWorkspace.name} · conflict`,
          message: `Skipped overwriting ${rep.conflicts.length} local file(s): ${rep.conflicts.slice(0, 5).join(", ")}${rep.conflicts.length > 5 ? "…" : ""}`,
        });
      }
      if (!silent || parts.length > 0) {
        const suffix = rep.skippedDelete ? " (delete guard active)" : "";
        showToast(
          parts.length
            ? `Synced ${parts.join(" ")} in ${rep.durationMs}ms${suffix}`
            : `Up to date (${rep.unchanged} unchanged, ${rep.durationMs}ms)${suffix}`,
          rep.conflicts?.length || rep.skippedDelete ? "warn" : "ok",
        );
      }
      await refreshGitStatus();
    } catch (e) {
      logOpen = true;
      showToast(`Sync failed: ${e}`, "err");
    } finally {
      syncing = false;
      syncCancelRequested = false;
      syncProgress = "";
      if (realtimeQueue.length > 0 && activeWorkspace && teamConfig) {
        const nextBatch = realtimeQueue;
        realtimeQueue = [];
        void handleRealtimeDDL(activeWorkspace, teamConfig, nextBatch);
      }
    }
  }

  async function openDiff(change: FileChange) {
    if (!activeWorkspace) return;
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
      viewerContent = res.diff || "";
    } catch (e) {
      viewerContent = "";
      showToast(String(e), "err");
    } finally {
      viewerLoading = false;
    }
  }

  async function openFilePreview(path: string) {
    if (!activeWorkspace) return;
    viewerMode = "file";
    viewerPath = path;
    viewerStaged = false;
    viewerLoading = true;
    try {
      const res = await invoke<{ content: string }>("dbsync/file/read", {
        workspaceId: activeWorkspace.id,
        path,
      });
      viewerContent = res.content || "";
    } catch (e) {
      viewerContent = "";
      showToast(String(e), "err");
    } finally {
      viewerLoading = false;
    }
  }

  async function stagePaths(paths: string[]) {
    if (!activeWorkspace) return;
    gitBusy = true;
    gitBusyLabel = paths.length === 0 ? "Staging all files…" : `Staging ${paths.length} file(s)…`;
    try {
      await invoke("dbsync/git/stage", { workspaceId: activeWorkspace.id, paths }, 120000);
      gitBusyLabel = "Refreshing Git status…";
      await refreshGitStatus();
    } catch (e) {
      appendLog({ level: "err", scope: "git:stage", message: String(e) });
      showToast(String(e), "err");
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  async function unstagePaths(paths: string[]) {
    if (!activeWorkspace) return;
    gitBusy = true;
    gitBusyLabel = paths.length === 0 ? "Unstaging all files…" : `Unstaging ${paths.length} file(s)…`;
    try {
      await invoke("dbsync/git/unstage", { workspaceId: activeWorkspace.id, paths }, 120000);
      gitBusyLabel = "Refreshing Git status…";
      await refreshGitStatus();
    } catch (e) {
      appendLog({ level: "err", scope: "git:unstage", message: String(e) });
      showToast(String(e), "err");
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  function confirmDiscard(change: FileChange) {
    if (!activeWorkspace) return;
    confirmState = {
      open: true,
      title: "Discard changes",
      message: `Discard local changes to "${change.path}"? This cannot be undone.`,
      confirmLabel: "Discard",
      danger: true,
      action: async () => {
        confirmState.open = false;
        gitBusy = true;
        try {
          await invoke("dbsync/git/discard", {
            workspaceId: activeWorkspace!.id,
            paths: [change.path],
            untracked: Boolean(change.untracked),
          });
          if (viewerPath === change.path) {
            viewerPath = "";
            viewerContent = "";
          }
          await refreshGitStatus();
        } catch (e) {
          showToast(String(e), "err");
        } finally {
          gitBusy = false;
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
          }>("dbsync/git/discardExternal", {
            workspaceId: activeWorkspace!.id,
            pullAfter,
          }, 120000);
          if (pullAfter && res.pullError) {
            appendLog({ level: "warn", scope: "git:pull", message: res.pullError });
            showToast(`Discarded ${res.discardedCount} external file(s), but pull failed: ${res.pullError}`, "warn");
          } else if (pullAfter) {
            appendLog({ level: "ok", scope: "git:pull", message: res.pullMessage || "Pull complete" });
            showToast(`Discarded ${res.discardedCount} external file(s) & pulled latest!`);
          } else {
            showToast(`Discarded ${res.discardedCount} external DB update(s)`);
          }
          await refreshGitStatus();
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
    if (reason === "added_in_both") return "Conflict: added both locally and in DB (kept local file)";
    return "Conflict: modified both in My Changeset and in DB (kept local file)";
  }

  async function handleCommit(pushAfter: boolean, forceGuard = false, forceExternal = false) {
    if (!activeWorkspace) return;
    if (repoStatus.staged.length === 0) {
      showToast("Stage at least one file before committing.", "warn");
      return;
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
    gitBusyLabel = pushAfter
      ? `Committing & pushing ${repoStatus.staged.length.toLocaleString()} file(s)…`
      : `Committing ${repoStatus.staged.length.toLocaleString()} file(s)…`;
    appendLog({
      level: "step",
      scope: pushAfter ? "git:commit+push" : "git:commit",
      message: `${pushAfter ? "Committing & pushing" : "Committing"} ${repoStatus.staged.length} staged file(s)…`,
    });
    try {
      const res = await invoke<{ commit?: string; push?: string }>(
        "dbsync/git/commit",
        {
          workspaceId: activeWorkspace.id,
          message: commitMessage,
          push: pushAfter,
          forceGuard,
        },
        180000,
      );
      userEditedCommit = false;
      commitMessage = "";
      appendLog({
        level: "ok",
        scope: pushAfter ? "git:commit+push" : "git:commit",
        message: [res?.commit, res?.push].filter(Boolean).join(" | ") || "Done",
      });
      showToast(pushAfter ? "Committed and pushed!" : "Committed!");
      await refreshGitStatus();
    } catch (e) {
      appendLog({
        level: "err",
        scope: pushAfter ? "git:commit+push" : "git:commit",
        message: String(e),
      });
      logOpen = true;
      showToast(String(e), "err");
      // Always refresh status on error (e.g. if commit succeeded before timeout or push failed).
      await refreshGitStatus();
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
    }
  }

  async function openBranchMenu() {
    if (!activeWorkspace) return;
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
    try {
      await invoke("dbsync/git/checkout", {
        workspaceId: activeWorkspace.id,
        branch: branch.trim(),
        createNew,
      });
      branchMenuOpen = false;
      newBranchName = "";
      showToast(`Switched to branch ${branch.trim()}`);
      await refreshGitStatus();
    } catch (e) {
      appendLog({ level: "err", scope: "git:checkout", message: String(e) });
      showToast(String(e), "err");
    } finally {
      gitBusy = false;
    }
  }

  async function handleGitRemoteOp(op: "fetch" | "pull" | "push", setUpstream = false) {
    if (!activeWorkspace) return;
    gitBusy = true;
    gitBusyLabel = `${op[0].toUpperCase()}${op.slice(1)}ing${setUpstream ? " (-u)" : ""}…`;
    try {
      const params: Record<string, unknown> = { workspaceId: activeWorkspace.id };
      if (op === "push" && setUpstream) params.setUpstream = true;
      const res = await invoke<{ message?: string }>(`dbsync/git/${op}`, params, 180000);
      appendLog({ level: "ok", scope: `git:${op}`, message: res.message || `${op} completed` });
      showToast(res.message || `${op} completed`);
      await refreshGitStatus();
    } catch (e) {
      appendLog({ level: "err", scope: `git:${op}`, message: String(e) });
      logOpen = true;
      showToast(String(e), "err");
    } finally {
      gitBusy = false;
      gitBusyLabel = "";
    }
  }

  function objectTypeTag(path: string): string {
    const parts = path.split("/");
    if (parts.length >= 3) {
      return parts[parts.length - 2].replace("_bodies", " body").replace("materialized_", "mat ");
    }
    return "file";
  }

  async function handleSettingsSaved(ws: WorkspaceMapping, cfg: TeamConfig) {
    const idx = workspaces.findIndex((w) => w.id === ws.id);
    if (idx >= 0) workspaces[idx] = ws;
    else workspaces = [...workspaces, ws];
    activeWorkspaceId = ws.id;
    teamConfig = cfg;
    showToast(`Saved workspace "${ws.name}"`);
    await refreshGitStatus();
  }
</script>

<div class="app">
  <!-- Header Bar -->
  <header class="topbar">
    <div class="topbar-left">
      <strong class="brand">DB Git Sync</strong>
      {#if workspaces.length > 0}
        <select
          class="dbx-select ws-select"
          value={activeWorkspaceId}
          onchange={(e) => selectWorkspace(e.currentTarget.value)}
        >
          {#each workspaces as ws (ws.id)}
            <option value={ws.id}>{ws.name} ({ws.dialect} · {ws.environment})</option>
          {/each}
        </select>
      {/if}

      {#if activeWorkspace && repoStatus.isRepo}
        <div class="branch-wrap">
          <button class="dbx-btn dbx-btn--ghost branch-btn" type="button" onclick={openBranchMenu}>
            ⎇ {repoStatus.branch || "HEAD"}
            {#if repoStatus.ahead > 0}↑{repoStatus.ahead}{/if}
            {#if repoStatus.behind > 0}↓{repoStatus.behind}{/if}
          </button>

          {#if branchGuard?.blocked}
            <span class="dbx-badge guard-badge" title="Branch-Env Guard active">
              🛡 {branchGuard.env} → {branchGuard.branch}
            </span>
          {/if}

          {#if branchMenuOpen}
            <div class="branch-popover dbx-card">
              <input
                class="dbx-input"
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
                    {b === branches.current ? "● " : ""}{b}
                  </button>
                {/each}
              </div>
              <div class="new-branch-row">
                <input
                  class="dbx-input"
                  placeholder="new-branch-name"
                  bind:value={newBranchName}
                />
                <button
                  class="dbx-btn dbx-btn--primary"
                  type="button"
                  disabled={!newBranchName.trim() || gitBusy}
                  onclick={() => handleCheckout(newBranchName, true)}
                >
                  Create
                </button>
              </div>
              <div class="remote-row">
                <button
                  class="dbx-btn"
                  type="button"
                  disabled={gitBusy || !repoStatus.hasRemote}
                  title={repoStatus.hasRemote ? "git fetch --prune" : "Configure a Git remote in Settings first"}
                  onclick={() => handleGitRemoteOp("fetch")}
                >
                  Fetch
                </button>
                <button
                  class="dbx-btn"
                  type="button"
                  disabled={gitBusy || !repoStatus.hasRemote}
                  title={repoStatus.hasRemote ? "git pull --ff-only" : "Configure a Git remote in Settings first"}
                  onclick={() => handleGitRemoteOp("pull")}
                >
                  Pull
                </button>
                <button
                  class="dbx-btn"
                  type="button"
                  disabled={gitBusy || !repoStatus.hasRemote}
                  title={repoStatus.hasRemote ? (repoStatus.upstream ? "git push" : "git push -u origin <branch>") : "Configure a Git remote in Settings first"}
                  onclick={() => handleGitRemoteOp("push", !repoStatus.upstream)}
                >
                  {repoStatus.hasRemote && !repoStatus.upstream ? "Push (-u)" : "Push"}
                </button>
              </div>
              <button
                class="mini-action remote-manage-btn"
                type="button"
                onclick={async () => {
                  branchMenuOpen = false;
                  connections = await listConnections().catch(() => connections);
                  editingWorkspace = activeWorkspace;
                  settingsOpen = true;
                }}
              >
                {repoStatus.hasRemote ? "Manage remote (origin)…" : "No remote — Add remote…"}
              </button>
            </div>
          {/if}
        </div>
      {/if}
    </div>

    <div class="topbar-right">
      {#if activeWorkspace}
        <span
          class={["live-pill", realtimeActive ? "on" : "off"]}
          title={realtimeActive
            ? "Realtime DDL auto-sync active (host.observe:queries)"
            : "Realtime observation unavailable on this host — use Sync Now or enable polling in Settings"}
        >
          ● {realtimeActive ? "Live" : "Manual"}
        </span>
      {/if}
      <span class="sync-status">
        {#if syncing}{syncProgress || "Syncing…"}{:else}Last sync: {lastSyncedLabel}{/if}
      </span>
      <button
        class="dbx-btn dbx-btn--ghost"
        type="button"
        disabled={!activeWorkspace}
        onclick={() => (fuzzyOpen = true)}
        title="Fuzzy Find (Ctrl+K)"
      >
        ⌕ Search <kbd>Ctrl+K</kbd>
      </button>
      <button
        class="dbx-btn dbx-btn--ghost"
        type="button"
        onclick={() => (logOpen = !logOpen)}
        title="Toggle verbose sync log"
      >
        Logs ({logEntries.length})
      </button>
      {#if syncing}
        <button
          class="dbx-btn dbx-btn--danger"
          type="button"
          onclick={() => (syncCancelRequested = true)}
        >
          Cancel
        </button>
      {/if}
      <button
        class="dbx-btn dbx-btn--ghost"
        type="button"
        disabled={!activeWorkspace}
        onclick={() => (deployOpen = true)}
        title="Detect local Git → DB drift & generate migration SQL"
      >
        ↑ Deploy
      </button>
      <button
        class="dbx-btn dbx-btn--primary"
        type="button"
        disabled={!activeWorkspace || syncing}
        onclick={() => handleSyncNow(false)}
      >
        {syncing ? "Syncing…" : "Sync Now"}
      </button>
      <button
        class="dbx-btn"
        type="button"
        onclick={async () => {
          connections = await listConnections().catch(() => connections);
          editingWorkspace = activeWorkspace;
          settingsOpen = true;
        }}
      >
        Settings
      </button>
      <button
        class="dbx-btn dbx-btn--ghost"
        type="button"
        title="Add new workspace"
        onclick={async () => {
          connections = await listConnections().catch(() => connections);
          editingWorkspace = null;
          settingsOpen = true;
        }}
      >
        +
      </button>
    </div>
  </header>

  {#if toastMsg}
    <div class={["toast", toastKind]}>{toastMsg}</div>
  {/if}

  {#if !ready}
    <div class="center-empty">Connecting to DBX plugin host…</div>
  {:else if !activeWorkspace}
    <div class="center-empty">
      <h2>Welcome to DB Git Sync</h2>
      <p>
        Link a PostgreSQL or Oracle connection in DBX to a local Git repository to track tables, views, procedures, functions, packages, indexes, triggers, sequences, and types automatically.
      </p>
      <button
        class="dbx-btn dbx-btn--primary"
        type="button"
        onclick={async () => {
          connections = await listConnections().catch(() => connections);
          editingWorkspace = null;
          settingsOpen = true;
        }}
      >
        Configure First Workspace
      </button>
    </div>
  {:else if !repoStatus.isRepo}
    <div class="center-empty">
      <h2>Not a Git repository yet</h2>
      <p><code>{activeWorkspace.repoPath}</code> has not been initialized with Git.</p>
      <button
        class="dbx-btn dbx-btn--primary"
        type="button"
        onclick={async () => {
          try {
            await invoke("dbsync/git/init", { repoPath: activeWorkspace!.repoPath });
            showToast("Initialized Git repository!");
            await refreshGitStatus();
          } catch (e) {
            showToast(String(e), "err");
          }
        }}
      >
        Initialize Git Here
      </button>
    </div>
  {:else}
    <!-- Split Source Control Workspace -->
    <div class="workspace">
      <aside class="left-pane">
        <div class="filter-bar">
          <input
            class="dbx-input"
            placeholder="Filter changed files…"
            bind:value={changeFilter}
          />
          <button
            class="dbx-btn dbx-btn--ghost"
            type="button"
            onclick={refreshGitStatus}
            title="Refresh Git status"
          >
            ↻
          </button>
        </div>

        {#if gitBusy && gitBusyLabel}
          <div class="git-busy-bar">
            <span class="spinner" aria-hidden="true"></span>
            <span>{gitBusyLabel}</span>
          </div>
        {/if}

        <div
          class="changes-scroll"
          bind:clientHeight={changesViewportH}
          onscroll={(e) => (changesScrollTop = e.currentTarget.scrollTop)}
        >
          <div class="vlist-spacer" style="height:{changeRows.length * ROW_H}px">
            {#each visibleChangeRows as { row, top } (row.key)}
              {#if row.kind === "header"}
                <div class={["group-header", "vrow", row.section === "external" && "ext-header"]} style="transform:translateY({top}px)">
                  {#if row.section === "staged"}
                    <span>STAGED CHANGES ({row.count.toLocaleString()})</span>
                    {#if repoStatus.staged.length > 0}
                      <button
                        class="mini-action"
                        type="button"
                        disabled={gitBusy}
                        onclick={() => unstagePaths([])}
                      >
                        Unstage All
                      </button>
                    {/if}
                  {:else if row.section === "mine"}
                    <span>MY CHANGESET ({row.count.toLocaleString()})</span>
                    {#if mineUnstagedAll.length > 0}
                      <button
                        class="mini-action"
                        type="button"
                        disabled={gitBusy}
                        onclick={() => stagePaths(externalUnstagedAll.length === 0 ? [] : mineUnstagedAll.map((f) => f.path))}
                        title="Stage only My Changeset files (excludes External DB Updates)"
                      >
                        Stage All
                      </button>
                    {/if}
                  {:else}
                    <button
                      class="ext-toggle"
                      type="button"
                      onclick={() => (externalExpanded = !externalExpanded)}
                    >
                      {externalExpanded ? "▾" : "▸"} EXTERNAL DB UPDATES ({row.count.toLocaleString()})
                    </button>
                    <span class="ext-pill">Sync Now</span>
                  {/if}
                </div>
              {:else if row.kind === "ext-bar"}
                <div class="ext-bar vrow" style="transform:translateY({top}px)">
                  <button
                    class="mini-action"
                    type="button"
                    disabled={gitBusy}
                    onclick={() => stagePaths(mineUnstagedAll.length === 0 ? [] : externalUnstagedAll.map((f) => f.path))}
                    title="Deliberately stage External DB Updates"
                  >
                    Stage External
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
                      Discard & Pull
                    </button>
                  {/if}
                </div>
              {:else if row.kind === "empty"}
                <div class="clean-msg vrow" style="transform:translateY({top}px)">{row.text}</div>
              {:else}
                <div
                  class={[
                    "file-row",
                    "vrow",
                    row.change.origin === "external" && "ext-row",
                    row.change.origin === "conflict" && "conflict-row",
                    viewerMode === "diff" && viewerStaged === row.change.staged && viewerPath === row.change.path && "active",
                  ]}
                  style="transform:translateY({top}px)"
                >
                  <button class="file-main" type="button" onclick={() => openDiff(row.change)}>
                    <span class={["status-dot", row.change.status]}>{row.change.status}</span>
                    <span class="file-name" title={row.change.path}>{row.change.path}</span>
                    {#if row.change.origin === "conflict"}
                      <span class="origin-tag conflict" title={conflictTooltip(row.change.conflictReason)}>CONFLICT</span>
                    {:else if row.change.origin === "mine_on_external"}
                      <span class="origin-tag ext-plus" title="Edited on top of an External DB Update — committing includes that DB change in this file.">EXT+</span>
                    {:else if row.change.origin === "external" && row.change.staged}
                      <span class="origin-tag ext" title="Staged from External DB Updates (Sync Now)">EXT</span>
                    {:else}
                      <span class="obj-tag">{objectTypeTag(row.change.path)}</span>
                    {/if}
                  </button>
                  {#if row.change.staged}
                    <button
                      class="row-btn"
                      type="button"
                      title="Unstage"
                      disabled={gitBusy}
                      onclick={() => unstagePaths([row.change.path])}
                    >
                      −
                    </button>
                  {:else}
                    <button
                      class="row-btn"
                      type="button"
                      title="Discard"
                      disabled={gitBusy}
                      onclick={() => confirmDiscard(row.change)}
                    >
                      ↺
                    </button>
                    <button
                      class="row-btn"
                      type="button"
                      title="Stage"
                      disabled={gitBusy}
                      onclick={() => stagePaths([row.change.path])}
                    >
                      +
                    </button>
                  {/if}
                </div>
              {/if}
            {/each}
          </div>
        </div>

        <!-- Commit Box -->
        <div class="commit-box">
          {#if repoStatus.hasHead !== false && (stagedExternalCount > 0 || stagedEditedOnExternalCount > 0)}
            <div class="commit-warn">
              {#if stagedExternalCount > 0}
                ⚠ {stagedExternalCount} staged External DB update(s)
              {/if}
              {#if stagedExternalCount > 0 && stagedEditedOnExternalCount > 0} · {/if}
              {#if stagedEditedOnExternalCount > 0}
                {stagedEditedOnExternalCount} edited on top of External (EXT+)
              {/if}
            </div>
          {/if}
          <textarea
            class="dbx-textarea commit-input"
            rows="3"
            placeholder="Conventional commit message…"
            bind:value={commitMessage}
            oninput={() => (userEditedCommit = true)}
          ></textarea>
          <div class="commit-actions">
            {#if capabilities.aiCompletion}
              <button
                class="dbx-btn dbx-btn--ghost"
                type="button"
                disabled={gitBusy || (repoStatus.staged.length === 0 && repoStatus.unstaged.length === 0)}
                onclick={handleAISummarize}
                title="Summarize with DBX AI"
              >
                ✨ AI
              </button>
            {/if}
            <button
              class="dbx-btn"
              type="button"
              disabled={gitBusy || repoStatus.staged.length === 0 || !commitMessage.trim()}
              onclick={() => handleCommit(false)}
            >
              Commit
            </button>
            <button
              class="dbx-btn dbx-btn--primary"
              type="button"
              disabled={gitBusy || repoStatus.staged.length === 0 || !commitMessage.trim()}
              onclick={() => handleCommit(true)}
            >
              Commit & Push
            </button>
          </div>
        </div>
      </aside>

      <main class="right-pane">
        <DiffViewer
          path={viewerPath}
          mode={viewerMode}
          staged={viewerStaged}
          content={viewerContent}
          loading={viewerLoading}
        />
      </main>
    </div>
  {/if}

  {#if logOpen}
    <section class="log-drawer">
      <header class="log-header">
        <span class="log-title">
          Verbose Sync Log ({logEntries.length})
          {#if syncing && syncProgress}
            <span class="log-live">· {syncProgress}</span>
          {/if}
        </span>
        <div class="log-actions">
          <button class="mini-action" type="button" onclick={copyLogs} disabled={logEntries.length === 0}>
            Copy Log
          </button>
          <button class="mini-action" type="button" onclick={() => (logEntries = [])} disabled={logEntries.length === 0}>
            Clear
          </button>
          <button class="mini-action" type="button" onclick={() => (logOpen = false)}>
            Hide
          </button>
        </div>
      </header>
      <div class="log-body" bind:this={logContainer}>
        {#if logEntries.length === 0}
          <div class="log-empty">No sync logs yet. Click "Sync Now" to stream live step-by-step progress.</div>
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
</div>

<FuzzyFinder
  open={fuzzyOpen}
  workspaceId={activeWorkspaceId}
  onClose={() => (fuzzyOpen = false)}
  onSelectPath={openFilePreview}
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
  onGitChanged={() => refreshGitStatus()}
  onDeleted={async (deletedId) => {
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
  :global(*) {
    box-sizing: border-box;
  }
  :global(body) {
    margin: 0;
    font-family: Inter, ui-sans-serif, system-ui, sans-serif;
    background: var(--color-background, Canvas);
    color: var(--color-foreground, CanvasText);
    overflow: hidden;
  }
  .app {
    height: 100vh;
    display: flex;
    flex-direction: column;
  }
  .topbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 12px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 12%, transparent);
    flex-shrink: 0;
    flex-wrap: wrap;
  }
  .topbar-left,
  .topbar-right {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .brand {
    font-size: 13px;
    letter-spacing: -0.01em;
  }
  .ws-select {
    max-width: 240px;
    padding: 4px 8px;
    font-size: 12px;
  }
  .branch-wrap {
    position: relative;
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .branch-btn {
    font-family: ui-monospace, monospace;
    font-size: 12px;
  }
  .guard-badge {
    border-color: #f59e0b;
    color: #f59e0b;
    font-size: 11px;
  }
  .branch-popover {
    position: absolute;
    top: calc(100% + 4px);
    left: 0;
    width: 280px;
    padding: 10px;
    z-index: 60;
    display: flex;
    flex-direction: column;
    gap: 8px;
    background: var(--color-background, #18181b);
    box-shadow: 0 14px 36px rgba(0, 0, 0, 0.35);
  }
  .branch-list {
    max-height: 160px;
    overflow: auto;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .branch-item {
    border: 0;
    background: transparent;
    color: inherit;
    text-align: left;
    padding: 5px 8px;
    border-radius: 5px;
    cursor: pointer;
    font-size: 12px;
    font-family: ui-monospace, monospace;
  }
  .branch-item:hover,
  .branch-item.current {
    background: color-mix(in srgb, #3b82f6 18%, transparent);
  }
  .new-branch-row,
  .remote-row {
    display: flex;
    gap: 6px;
  }
  .new-branch-row .dbx-input {
    flex: 1;
  }
  .remote-row {
    justify-content: space-between;
  }
  .remote-manage-btn {
    text-align: center;
    padding: 4px 0 0;
  }
  .sync-status {
    font-size: 11px;
    opacity: 0.68;
  }
  .live-pill {
    font-size: 10px;
    font-weight: 600;
    padding: 2px 6px;
    border-radius: 999px;
    letter-spacing: 0.02em;
  }
  .live-pill.on {
    background: rgba(34, 197, 94, 0.16);
    color: #22c55e;
  }
  .live-pill.off {
    background: color-mix(in srgb, currentColor 10%, transparent);
    opacity: 0.65;
  }
  kbd {
    font-family: ui-monospace, monospace;
    font-size: 10px;
    padding: 1px 4px;
    border-radius: 3px;
    border: 1px solid color-mix(in srgb, currentColor 25%, transparent);
    margin-left: 4px;
  }
  .toast {
    padding: 6px 12px;
    font-size: 12px;
    flex-shrink: 0;
    border-bottom: 1px solid color-mix(in srgb, currentColor 10%, transparent);
  }
  .toast.ok {
    background: rgba(22, 163, 74, 0.14);
    color: #22c55e;
  }
  .toast.warn {
    background: rgba(245, 158, 11, 0.14);
    color: #f59e0b;
  }
  .toast.err {
    background: rgba(220, 38, 38, 0.14);
    color: #ef4444;
  }
  .center-empty {
    flex: 1;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    text-align: center;
    gap: 10px;
    padding: 32px;
  }
  .center-empty p {
    max-width: 520px;
    font-size: 13px;
    opacity: 0.75;
    line-height: 1.5;
  }
  .workspace {
    flex: 1;
    display: grid;
    grid-template-columns: minmax(300px, 360px) 1fr;
    min-height: 0;
  }
  .left-pane {
    display: flex;
    flex-direction: column;
    min-height: 0;
    border-right: 1px solid color-mix(in srgb, currentColor 12%, transparent);
  }
  .filter-bar {
    display: flex;
    gap: 6px;
    padding: 8px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 10%, transparent);
  }
  .filter-bar .dbx-input {
    flex: 1;
    font-size: 12px;
    padding: 5px 8px;
  }
  .git-busy-bar {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 10px;
    font-size: 11px;
    color: #60a5fa;
    background: color-mix(in srgb, #3b82f6 12%, transparent);
    border-bottom: 1px solid color-mix(in srgb, #3b82f6 25%, transparent);
    flex-shrink: 0;
  }
  .spinner {
    width: 11px;
    height: 11px;
    border-radius: 50%;
    border: 2px solid color-mix(in srgb, #60a5fa 30%, transparent);
    border-top-color: #60a5fa;
    animation: dbsync-spin 0.7s linear infinite;
    flex-shrink: 0;
  }
  @keyframes dbsync-spin {
    to {
      transform: rotate(360deg);
    }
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
    height: 28px;
  }
  .group-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 6px 10px;
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.06em;
    opacity: 0.7;
  }
  .group-header.ext-header {
    border-top: 1px solid color-mix(in srgb, currentColor 10%, transparent);
    background: color-mix(in srgb, #f59e0b 6%, transparent);
    opacity: 0.9;
  }
  .ext-toggle {
    border: 0;
    background: transparent;
    color: inherit;
    font: inherit;
    letter-spacing: inherit;
    cursor: pointer;
    padding: 0;
    text-align: left;
  }
  .ext-pill {
    font-size: 9px;
    font-weight: 600;
    letter-spacing: 0.02em;
    padding: 1px 5px;
    border-radius: 999px;
    background: rgba(245, 158, 11, 0.16);
    color: #f59e0b;
    text-transform: none;
  }
  .ext-bar {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 0 10px;
    background: color-mix(in srgb, #f59e0b 4%, transparent);
    border-bottom: 1px solid color-mix(in srgb, currentColor 8%, transparent);
  }
  .warn-action {
    color: #f59e0b;
  }
  .file-row.ext-row {
    opacity: 0.84;
  }
  .file-row.conflict-row {
    background: rgba(239, 68, 68, 0.08);
  }
  .origin-tag {
    font-size: 9px;
    font-weight: 700;
    padding: 1px 4px;
    border-radius: 3px;
    flex-shrink: 0;
    letter-spacing: 0.02em;
  }
  .origin-tag.ext {
    background: rgba(245, 158, 11, 0.18);
    color: #f59e0b;
  }
  .origin-tag.ext-plus {
    background: rgba(245, 158, 11, 0.24);
    color: #fbbf24;
  }
  .origin-tag.conflict {
    background: rgba(239, 68, 68, 0.22);
    color: #f87171;
  }
  .commit-warn {
    font-size: 11px;
    padding: 4px 8px;
    border-radius: 4px;
    background: rgba(245, 158, 11, 0.14);
    color: #f59e0b;
    border: 1px solid rgba(245, 158, 11, 0.28);
  }
  .mini-action {
    border: 0;
    background: transparent;
    color: #60a5fa;
    cursor: pointer;
    font-size: 11px;
    padding: 0;
  }
  .file-row {
    display: flex;
    align-items: center;
    padding: 2px 6px;
    gap: 2px;
  }
  .file-row.active,
  .file-row:hover {
    background: color-mix(in srgb, currentColor 7%, transparent);
  }
  .file-main {
    flex: 1;
    min-width: 0;
    border: 0;
    background: transparent;
    color: inherit;
    display: flex;
    align-items: center;
    gap: 6px;
    text-align: left;
    padding: 4px;
    cursor: pointer;
    font-size: 12px;
  }
  .status-dot {
    font-family: ui-monospace, monospace;
    font-size: 11px;
    font-weight: 700;
    width: 14px;
    flex-shrink: 0;
  }
  .status-dot.A,
  .status-dot.U {
    color: #22c55e;
  }
  .status-dot.M {
    color: #f59e0b;
  }
  .status-dot.D {
    color: #ef4444;
  }
  .file-name {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-family: ui-monospace, monospace;
    font-size: 11.5px;
  }
  .obj-tag {
    font-size: 9px;
    opacity: 0.55;
    text-transform: uppercase;
    flex-shrink: 0;
  }
  .row-btn {
    border: 0;
    background: transparent;
    color: inherit;
    opacity: 0.7;
    cursor: pointer;
    width: 22px;
    height: 22px;
    border-radius: 4px;
    font-size: 13px;
  }
  .row-btn:hover {
    opacity: 1;
    background: color-mix(in srgb, currentColor 12%, transparent);
  }
  .clean-msg {
    padding: 16px 12px;
    font-size: 12px;
    opacity: 0.6;
    text-align: center;
  }
  .commit-box {
    border-top: 1px solid color-mix(in srgb, currentColor 12%, transparent);
    padding: 8px;
    display: flex;
    flex-direction: column;
    gap: 8px;
    flex-shrink: 0;
  }
  .commit-input {
    width: 100%;
    resize: vertical;
    font-size: 12px;
  }
  .commit-actions {
    display: flex;
    justify-content: flex-end;
    gap: 6px;
  }
  .right-pane {
    min-width: 0;
    min-height: 0;
  }
  .log-drawer {
    height: 190px;
    flex-shrink: 0;
    border-top: 1px solid color-mix(in srgb, currentColor 16%, transparent);
    background: color-mix(in srgb, var(--color-background, Canvas) 92%, black);
    display: flex;
    flex-direction: column;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 11px;
  }
  .log-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 5px 10px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 10%, transparent);
    flex-shrink: 0;
  }
  .log-title {
    font-weight: 600;
    font-family: Inter, ui-sans-serif, system-ui, sans-serif;
    font-size: 11px;
  }
  .log-live {
    font-weight: 400;
    opacity: 0.72;
    margin-left: 6px;
  }
  .log-actions {
    display: flex;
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
    opacity: 0.55;
    padding: 12px 0;
  }
  .log-line {
    display: flex;
    gap: 6px;
    align-items: baseline;
    white-space: pre-wrap;
    word-break: break-word;
  }
  .log-ts {
    opacity: 0.48;
    flex-shrink: 0;
  }
  .log-lvl {
    font-weight: 700;
    width: 38px;
    flex-shrink: 0;
  }
  .log-lvl.info {
    color: #60a5fa;
  }
  .log-lvl.step {
    color: #a78bfa;
  }
  .log-lvl.ok {
    color: #22c55e;
  }
  .log-lvl.warn {
    color: #f59e0b;
  }
  .log-lvl.err {
    color: #ef4444;
  }
  .log-scope {
    opacity: 0.7;
    flex-shrink: 0;
  }
  .log-msg {
    flex: 1;
  }
  .log-ms {
    color: #22c55e;
    opacity: 0.85;
    flex-shrink: 0;
  }
</style>
