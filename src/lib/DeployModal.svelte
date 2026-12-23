<script lang="ts">
  import DiffViewer from "./DiffViewer.svelte";
  import Icon from "./Icon.svelte";
  import {
    invoke,
    type BranchGuardState,
    type DeployPreview,
    type DriftItem,
    type DriftReport,
    type PreviewSection,
    type WorkspaceMapping,
  } from "./api";
  import { parseObjectPath } from "./pathUtils";
  import { tokenizeSqlLine } from "./sqlHighlight";

  interface Props {
    open: boolean;
    workspace: WorkspaceMapping | null;
    onClose: () => void;
    onToast: (msg: string, kind?: "ok" | "err" | "warn") => void;
    onVerifyResync: () => void;
  }

  let { open, workspace, onClose, onToast, onVerifyResync }: Props = $props();

  // Per-workspace in-memory report cache for instant reopen while rescanning in background
  interface CachedDeploy {
    report: DriftReport;
    branch: string;
    branchGuard: BranchGuardState | null;
    preview: DeployPreview | null;
  }
  const deployCache = new Map<string, CachedDeploy>();

  let scanning = $state(false);
  let generating = $state(false);
  let exporting = $state(false);
  let report = $state<DriftReport | null>(null);
  let branch = $state("");
  let branchGuard = $state<BranchGuardState | null>(null);
  let preview = $state<DeployPreview | null>(null);

  let filterText = $state("");
  let kindFilter = $state<"all" | "modified" | "added" | "deleted">("all");
  let viewMode = $state<"grouped" | "flat">("grouped");
  let collapsedPhases = $state<Record<string, boolean>>({});
  let selectedPaths = $state<Record<string, boolean>>({});
  let activePath = $state("");
  let rightTab = $state<"sql" | "diff">("sql");
  let warningsExpanded = $state(false);

  // Item Diff tab state (lazy loaded with race-condition guard)
  let itemDiffContent = $state("");
  let itemDiffMode = $state<"diff" | "file">("diff");
  let itemDiffLoading = $state(false);
  let itemDiffSeq = 0;

  let includeDrops = $state(false);
  let wrapTransaction = $state(true);
  let exportSlug = $state("");
  let overrideGuard = $state(false);
  let errMsg = $state("");
  let copied = $state(false);
  let copiedItem = $state(false);

  // Virtualization for drift rows
  let listEl = $state<HTMLDivElement | null>(null);
  let listScrollTop = $state(0);
  let listViewportH = $state(360);
  const ITEM_ROW_H = 32;
  const OVERSCAN = 12;

  // Virtualization for SQL preview
  let sqlEl = $state<HTMLDivElement | null>(null);
  let sqlScrollTop = $state(0);
  let sqlViewportH = $state(420);
  const SQL_ROW_H = 19;

  type DriftListRow =
    | {
        kind: "phase";
        key: string;
        phase: string;
        paths: string[];
        checkedCount: number;
        collapsed: boolean;
      }
    | {
        kind: "item";
        key: string;
        item: DriftItem;
        parsed: ReturnType<typeof parseObjectPath>;
      };

  const sectionByPath = $derived.by(() => {
    const map = new Map<string, PreviewSection>();
    for (const sec of preview?.sections || []) {
      map.set(sec.path, sec);
    }
    return map;
  });

  const activeSection = $derived(activePath ? sectionByPath.get(activePath) || null : null);

  const filteredItems = $derived.by<DriftItem[]>(() => {
    const items = report?.items || [];
    const q = filterText.trim().toLowerCase();
    return items.filter((it) => {
      if (kindFilter !== "all" && it.kind !== kindFilter) return false;
      if (q && !it.path.toLowerCase().includes(q) && !it.name.toLowerCase().includes(q)) return false;
      return true;
    });
  });

  const driftRows = $derived.by<DriftListRow[]>(() => {
    if (viewMode === "flat") {
      return filteredItems.map((it) => ({
        kind: "item",
        key: `i:${it.path}`,
        item: it,
        parsed: parseObjectPath(it.path),
      }));
    }
    const phaseMap = new Map<string, DriftItem[]>();
    for (const it of filteredItems) {
      const ph = it.phase || (it.kind === "deleted" ? "7. Drops" : "5. Objects");
      let arr = phaseMap.get(ph);
      if (!arr) {
        arr = [];
        phaseMap.set(ph, arr);
      }
      arr.push(it);
    }
    const phases = Array.from(phaseMap.keys()).sort();
    const out: DriftListRow[] = [];
    for (const ph of phases) {
      const list = phaseMap.get(ph)!;
      const paths = list.map((it) => it.path);
      const checkedCount = paths.filter((p) => Boolean(selectedPaths[p])).length;
      const collapsed = Boolean(collapsedPhases[ph]);
      out.push({
        kind: "phase",
        key: `p:${ph}`,
        phase: ph,
        paths,
        checkedCount,
        collapsed,
      });
      if (!collapsed) {
        for (const it of list) {
          out.push({
            kind: "item",
            key: `i:${it.path}`,
            item: it,
            parsed: parseObjectPath(it.path),
          });
        }
      }
    }
    return out;
  });

  const visibleItemPaths = $derived(
    driftRows
      .map((r, idx) => (r.kind === "item" ? { idx, item: r.item } : null))
      .filter((x): x is { idx: number; item: DriftItem } => x !== null),
  );

  const itemStart = $derived(Math.max(0, Math.floor(listScrollTop / ITEM_ROW_H) - OVERSCAN));
  const itemEnd = $derived(
    Math.min(driftRows.length, Math.ceil((listScrollTop + listViewportH) / ITEM_ROW_H) + OVERSCAN),
  );
  const visibleRows = $derived(
    driftRows.slice(itemStart, itemEnd).map((row, i) => ({
      row,
      top: (itemStart + i) * ITEM_ROW_H,
      sec: row.kind === "item" ? sectionByPath.get(row.item.path) || null : null,
    })),
  );

  const selectedList = $derived(
    (report?.items || []).filter((it) => selectedPaths[it.path]).map((it) => it.path),
  );

  const replaceableCount = $derived(
    (report?.items || []).filter((it) => Boolean(it.replaceable)).length,
  );

  const guardBlocked = $derived(
    Boolean(branchGuard?.blocked && !branchGuard.warnOnly && !overrideGuard),
  );

  const sqlRawLines = $derived.by(() => {
    const raw = preview?.sql || "";
    if (!raw) return [];
    return raw.replace(/\r\n/g, "\n").split("\n");
  });

  const sqlStart = $derived(Math.max(0, Math.floor(sqlScrollTop / SQL_ROW_H) - 24));
  const sqlEnd = $derived(
    Math.min(sqlRawLines.length, Math.ceil((sqlScrollTop + sqlViewportH) / SQL_ROW_H) + 24),
  );
  const visibleSqlLines = $derived(
    sqlRawLines.slice(sqlStart, sqlEnd).map((text, i) => {
      const num = sqlStart + i + 1;
      const inActive = Boolean(
        activeSection && num >= activeSection.startLine && num <= activeSection.endLine,
      );
      return {
        num,
        top: (sqlStart + i) * SQL_ROW_H,
        tokens: tokenizeSqlLine(text),
        inActive,
      };
    }),
  );

  let previewDebounce: ReturnType<typeof setTimeout> | undefined;
  let previewSeq = 0;
  let scanSeq = 0;

  $effect(() => {
    if (open && workspace) {
      filterText = "";
      kindFilter = "all";
      includeDrops = false;
      wrapTransaction = workspace.dialect === "postgres";
      overrideGuard = false;
      exportSlug = "";
      errMsg = "";
      rightTab = "sql";
      warningsExpanded = false;

      // Restore cached report immediately so reopen feels instant while fast rescan runs
      const cached = deployCache.get(workspace.id);
      if (cached) {
        report = cached.report;
        branch = cached.branch;
        branchGuard = cached.branchGuard;
        preview = cached.preview;
        const initSel: Record<string, boolean> = {};
        for (const it of cached.report.items || []) {
          initSel[it.path] = it.kind !== "deleted";
        }
        selectedPaths = initSel;
        activePath = cached.report.items[0]?.path || "";
      } else {
        report = null;
        preview = null;
        selectedPaths = {};
        activePath = "";
      }
      void scanDrift();
    }
  });

  function isInputEl(el: EventTarget | null): boolean {
    if (!(el instanceof HTMLElement)) return false;
    const t = el.tagName;
    return t === "INPUT" || t === "TEXTAREA" || t === "SELECT";
  }

  $effect(() => {
    if (!open) return;
    function onKey(e: KeyboardEvent) {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
        return;
      }
      if (isInputEl(e.target)) return;
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        if (visibleItemPaths.length === 0) return;
        e.preventDefault();
        const curIdx = visibleItemPaths.findIndex((x) => x.item.path === activePath);
        const delta = e.key === "ArrowDown" ? 1 : -1;
        const nextIdx =
          curIdx < 0
            ? delta > 0
              ? 0
              : visibleItemPaths.length - 1
            : Math.max(0, Math.min(visibleItemPaths.length - 1, curIdx + delta));
        const target = visibleItemPaths[nextIdx];
        focusItem(target.item);
        if (listEl) {
          const top = target.idx * ITEM_ROW_H;
          if (top < listEl.scrollTop) listEl.scrollTop = Math.max(0, top - ITEM_ROW_H);
          else if (top + ITEM_ROW_H > listEl.scrollTop + listEl.clientHeight) {
            listEl.scrollTop = top + ITEM_ROW_H - listEl.clientHeight + ITEM_ROW_H;
          }
        }
      } else if (e.key === " " && activePath) {
        e.preventDefault();
        toggleItem(activePath, !selectedPaths[activePath]);
      }
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  function focusItem(item: DriftItem) {
    activePath = item.path;
    if (rightTab === "sql") {
      jumpToSection(item.path);
    } else {
      void loadItemDiff(item);
    }
  }

  function jumpToSection(path: string) {
    const sec = sectionByPath.get(path);
    if (!sec || !sqlEl) return;
    const targetY = Math.max(0, (sec.startLine - 2) * SQL_ROW_H);
    sqlEl.scrollTop = targetY;
    sqlScrollTop = targetY;
  }

  async function loadItemDiff(item: DriftItem) {
    if (!workspace) return;
    const req = ++itemDiffSeq;
    itemDiffLoading = true;
    try {
      if (item.kind === "deleted") {
        itemDiffMode = "diff";
        itemDiffContent = `-- Local file was deleted from working tree.\n-- Object: ${item.schema}.${item.name} (${item.type})`;
        return;
      }
      const res = await invoke<{ diff: string }>("dbsync/git/diff", {
        workspaceId: workspace.id,
        path: item.path,
        staged: false,
        untracked: item.kind === "added",
      });
      if (req !== itemDiffSeq) return;
      if (res.diff && res.diff.trim()) {
        itemDiffMode = "diff";
        itemDiffContent = res.diff;
        return;
      }
      // Drift came from already-committed Git changes (e.g. git pull/checkout) -> show local SQL cleanly.
      const fileRes = await invoke<{ content: string }>("dbsync/file/read", {
        workspaceId: workspace.id,
        path: item.path,
      });
      if (req !== itemDiffSeq) return;
      itemDiffMode = "file";
      itemDiffContent = fileRes.content || "";
    } catch (e) {
      if (req === itemDiffSeq) {
        itemDiffMode = "file";
        itemDiffContent = `-- Failed to load diff: ${e}`;
      }
    } finally {
      if (req === itemDiffSeq) itemDiffLoading = false;
    }
  }

  function switchRightTab(next: "sql" | "diff") {
    rightTab = next;
    if (next === "diff") {
      const target =
        (report?.items || []).find((i) => i.path === activePath) || filteredItems[0] || null;
      if (target) {
        activePath = target.path;
        void loadItemDiff(target);
      }
    } else if (activePath) {
      queueMicrotask(() => jumpToSection(activePath));
    }
  }

  function schedulePreview(paths?: string[]) {
    clearTimeout(previewDebounce);
    const list = paths ?? selectedList;
    if (list.length === 0) {
      preview = null;
      return;
    }
    // Now that backend preview uses cached drift (<50ms), we can safely auto-preview immediately.
    previewDebounce = setTimeout(() => void generatePreview(list), 120);
  }

  async function scanDrift() {
    if (!workspace) return;
    const req = ++scanSeq;
    const wsId = workspace.id;
    scanning = true;
    errMsg = "";
    try {
      const res = await invoke<{
        report: DriftReport;
        branch: string;
        branchGuard?: BranchGuardState | null;
      }>("dbsync/deploy/drift", { workspaceId: wsId }, 120000);
      if (req !== scanSeq) return;
      report = res.report;
      branch = res.branch || "";
      branchGuard = res.branchGuard || null;

      // Default safety: auto-select modified & added; leave deleted unchecked unless opted in.
      const nextSel: Record<string, boolean> = {};
      for (const it of res.report.items || []) {
        nextSel[it.path] = it.kind !== "deleted";
      }
      selectedPaths = nextSel;
      if (!activePath || !res.report.items.some((i) => i.path === activePath)) {
        activePath = res.report.items[0]?.path || "";
      }

      const defaultPaths = (res.report.items || [])
        .filter((it) => nextSel[it.path])
        .map((it) => it.path);
      if (defaultPaths.length > 0) {
        await generatePreview(defaultPaths);
      } else {
        preview = null;
      }
      deployCache.set(wsId, {
        report: res.report,
        branch: res.branch || "",
        branchGuard: res.branchGuard || null,
        preview,
      });
    } catch (e) {
      if (req === scanSeq) errMsg = String(e);
    } finally {
      if (req === scanSeq) scanning = false;
    }
  }

  async function generatePreview(pathsOverride?: string[]) {
    if (!workspace) return;
    const paths = pathsOverride ?? selectedList;
    if (paths.length === 0) {
      preview = null;
      return;
    }
    const req = ++previewSeq;
    const wsId = workspace.id;
    generating = true;
    errMsg = "";
    try {
      const res = await invoke<{
        preview: DeployPreview;
        branchGuard?: BranchGuardState | null;
      }>(
        "dbsync/deploy/preview",
        {
          workspaceId: wsId,
          paths,
          includeDrops,
          wrapTransaction: workspace.dialect === "postgres" ? wrapTransaction : false,
        },
        60000,
      );
      if (req !== previewSeq) return;
      preview = res.preview;
      if (res.branchGuard) branchGuard = res.branchGuard;
      const cached = deployCache.get(wsId);
      if (cached) {
        deployCache.set(wsId, { ...cached, preview: res.preview });
      }
    } catch (e) {
      if (req === previewSeq) errMsg = String(e);
    } finally {
      if (req === previewSeq) generating = false;
    }
  }

  function applySelection(mode: "all" | "safe" | "none") {
    const next: Record<string, boolean> = { ...selectedPaths };
    for (const it of filteredItems) {
      if (mode === "all") next[it.path] = true;
      else if (mode === "safe") next[it.path] = Boolean(it.replaceable);
      else next[it.path] = false;
    }
    selectedPaths = next;
    schedulePreview((report?.items || []).filter((it) => next[it.path]).map((it) => it.path));
  }

  function togglePhase(paths: string[], checked: boolean) {
    const next = { ...selectedPaths };
    for (const p of paths) next[p] = checked;
    selectedPaths = next;
    schedulePreview((report?.items || []).filter((it) => next[it.path]).map((it) => it.path));
  }

  function toggleItem(path: string, checked: boolean) {
    const next = { ...selectedPaths, [path]: checked };
    selectedPaths = next;
    schedulePreview((report?.items || []).filter((it) => next[it.path]).map((it) => it.path));
  }

  let copyTimer: ReturnType<typeof setTimeout> | undefined;
  async function copyToClipboard(text: string): Promise<boolean> {
    try {
      const api = window.dbxPlugin as unknown as { copy?: (t: string) => Promise<void> };
      if (api?.copy) await api.copy(text);
      else await navigator.clipboard.writeText(text);
      return true;
    } catch (e) {
      onToast(`Copy failed: ${e}`, "err");
      return false;
    }
  }

  async function copySQL() {
    if (!preview?.sql) return;
    if (await copyToClipboard(preview.sql)) {
      copied = true;
      clearTimeout(copyTimer);
      copyTimer = setTimeout(() => (copied = false), 1500);
      onToast(`Copied deploy script (${preview.statementCount} statement(s)) to clipboard`);
    }
  }

  let copyItemTimer: ReturnType<typeof setTimeout> | undefined;
  async function copyActiveSectionSQL() {
    if (!activeSection || sqlRawLines.length === 0) return;
    const slice = sqlRawLines
      .slice(activeSection.startLine - 1, activeSection.endLine)
      .join("\n");
    if (await copyToClipboard(slice)) {
      copiedItem = true;
      clearTimeout(copyItemTimer);
      copyItemTimer = setTimeout(() => (copiedItem = false), 1500);
      onToast(`Copied SQL for ${parseObjectPath(activeSection.path).name}`);
    }
  }

  async function exportSQL() {
    if (!workspace || !preview?.sql) return;
    exporting = true;
    try {
      const slug = exportSlug.trim() || branch || "deploy";
      const res = await invoke<{ relativePath: string }>("dbsync/deploy/export", {
        workspaceId: workspace.id,
        slug,
        sql: preview.sql,
      });
      onToast(`Saved migration script to ${res.relativePath}`);
    } catch (e) {
      onToast(`Export failed: ${e}`, "err");
    } finally {
      exporting = false;
    }
  }
</script>

{#if open && workspace}
  <div class="backdrop" role="presentation">
    <div class="modal" role="dialog" aria-modal="true" aria-label="2-Way Deploy Preview">
      <header class="modal-head">
        <div class="head-left">
          <span class="head-icon"><Icon name="deploy" size={15} /></span>
          <div>
            <h2>Deploy Drift (Git → DB)</h2>
            <p class="sub">
              {workspace.name} · <code>{workspace.dialect}</code> · <code>{workspace.environment}</code>
              {#if branch}· <code>{branch}</code>{/if}
              {#if report}
                · {report.totalTracked.toLocaleString()} tracked ({report.durationMs}ms{#if report.filesRead != null} · {report.filesRead.toLocaleString()} read{/if})
              {/if}
            </p>
          </div>
        </div>
        <div class="head-actions">
          <button class="btn btn-ghost" type="button" disabled={scanning} onclick={scanDrift}>
            <Icon name="refresh" size={13} class={scanning ? "spin" : ""} />
            <span>{scanning ? "Scanning…" : "Rescan"}</span>
          </button>
          <button class="btn btn-ghost btn-icon" type="button" onclick={onClose} title="Close (Esc)">
            <Icon name="x" size={15} />
          </button>
        </div>
      </header>

      <!-- Non-destructive thin progress strip during scan/preview -->
      {#if scanning || generating}
        <div class="thin-progress">
          <div class="thin-bar"></div>
        </div>
      {/if}

      {#if branchGuard?.blocked}
        <div class={["guard-banner", overrideGuard && "overridden"]}>
          <span class="guard-text">
            <Icon name="shield" size={14} />
            <strong>Branch-Env Guard:</strong> env <code>{branchGuard.env}</code> protected on branch
            <code>{branchGuard.branch}</code> (rule <code>{branchGuard.pattern}</code>).
          </span>
          {#if !branchGuard.warnOnly}
            <label class="inline-check">
              <input type="checkbox" bind:checked={overrideGuard} />
              Override deliberately
            </label>
          {/if}
        </div>
      {/if}

      {#if errMsg}
        <div class="err-box">{errMsg}</div>
      {/if}

      <div class="split">
        <!-- Left: Grouped / Virtualized Drift Items -->
        <aside class="drift-pane">
          <div class="summary-row">
            <button
              type="button"
              class={["pill", kindFilter === "all" && "active"]}
              onclick={() => (kindFilter = "all")}
            >
              All ({report?.items.length ?? 0})
            </button>
            <button
              type="button"
              class={["pill mod", kindFilter === "modified" && "active"]}
              onclick={() => (kindFilter = "modified")}
            >
              ~ {report?.modifiedCount ?? 0}
            </button>
            <button
              type="button"
              class={["pill add", kindFilter === "added" && "active"]}
              onclick={() => (kindFilter = "added")}
            >
              + {report?.addedCount ?? 0}
            </button>
            <button
              type="button"
              class={["pill del", kindFilter === "deleted" && "active"]}
              onclick={() => (kindFilter = "deleted")}
            >
              − {report?.deletedCount ?? 0}
            </button>
          </div>

          <div class="filter-row">
            <input class="input filter-input" placeholder="Filter drift objects…" bind:value={filterText} />
            <div class="view-toggle">
              <button
                type="button"
                class={["vt-btn", viewMode === "grouped" && "active"]}
                title="Group by deploy execution order"
                onclick={() => (viewMode = "grouped")}
              >
                <Icon name="layers" size={12} />
              </button>
              <button
                type="button"
                class={["vt-btn", viewMode === "flat" && "active"]}
                title="Flat list"
                onclick={() => (viewMode = "flat")}
              >
                <Icon name="list" size={12} />
              </button>
            </div>
          </div>

          <div class="preset-row">
            <span class="preset-label">Select:</span>
            <button class="link-btn" type="button" onclick={() => applySelection("all")}>All</button>
            <button
              class="link-btn safe-btn"
              type="button"
              title="Select only CREATE OR REPLACE objects (views, procedures, functions, packages, triggers)"
              onclick={() => applySelection("safe")}
            >
              Safe ({replaceableCount})
            </button>
            <button class="link-btn" type="button" onclick={() => applySelection("none")}>None</button>
            <span class="sel-meta">{selectedList.length} checked</span>
          </div>

          <div
            class="item-list"
            bind:this={listEl}
            bind:clientHeight={listViewportH}
            onscroll={(e) => (listScrollTop = e.currentTarget.scrollTop)}
          >
            {#if !report && scanning}
              <div class="empty">
                <Icon name="refresh" size={14} class="spin" />
                <span>Scanning local files against DB state…</span>
              </div>
            {:else if !report || report.items.length === 0}
              <div class="empty">No local Git → DB drift detected. Local repo matches last synced DB snapshot.</div>
            {:else if driftRows.length === 0}
              <div class="empty">No drift items match filter.</div>
            {:else}
              <div class={["vlist-spacer", scanning && "dimmed"]} style="height:{driftRows.length * ITEM_ROW_H}px">
                {#each visibleRows as { row, top, sec } (row.key)}
                  {#if row.kind === "phase"}
                    <div class="phase-row vrow-item" style="transform:translateY({top}px)">
                      <input
                        type="checkbox"
                        checked={row.checkedCount === row.paths.length && row.paths.length > 0}
                        indeterminate={row.checkedCount > 0 && row.checkedCount < row.paths.length}
                        onchange={(e) => togglePhase(row.paths, e.currentTarget.checked)}
                        title={`Toggle all in ${row.phase}`}
                      />
                      <button
                        type="button"
                        class="phase-toggle"
                        onclick={() =>
                          (collapsedPhases = {
                            ...collapsedPhases,
                            [row.phase]: !row.collapsed,
                          })}
                      >
                        <Icon name={row.collapsed ? "chevron-right" : "chevron-down"} size={12} />
                        <span class="phase-name">{row.phase}</span>
                        <span class="phase-cnt">{row.checkedCount}/{row.paths.length}</span>
                      </button>
                    </div>
                  {:else}
                    <div
                      class={[
                        "drift-row",
                        "vrow-item",
                        activePath === row.item.path && "focused",
                        !selectedPaths[row.item.path] && "unchecked",
                      ]}
                      style="transform:translateY({top}px)"
                    >
                      <input
                        type="checkbox"
                        checked={Boolean(selectedPaths[row.item.path])}
                        onchange={(e) => toggleItem(row.item.path, e.currentTarget.checked)}
                        title="Include in migration script"
                      />
                      <button
                        type="button"
                        class="row-focus-btn"
                        onclick={() => focusItem(row.item)}
                        title={sec?.warnings?.length ? sec.warnings.join("\n") : row.item.path}
                      >
                        <span class={["kind-dot", row.item.kind]}>
                          {row.item.kind === "added" ? "A" : row.item.kind === "modified" ? "M" : "D"}
                        </span>
                        <span class="item-name">{row.parsed.name}</span>
                        <span class="item-dir">{row.parsed.dir}</span>
                        {#if sec?.hasWarning}
                          <span class="row-warn" title={sec.warnings?.join("\n")}>
                            <Icon name="alert" size={11} />
                          </span>
                        {/if}
                        <span class={["type-chip", row.parsed.typeTone]}>{row.parsed.typeShort}</span>
                      </button>
                    </div>
                  {/if}
                {/each}
              </div>
            {/if}
          </div>

          <div class="opts-box">
            <label class="inline-check">
              <input
                type="checkbox"
                bind:checked={includeDrops}
                onchange={() => void generatePreview()}
              />
              Include destructive <code>DROP</code>
            </label>
            {#if workspace.dialect === "postgres"}
              <label class="inline-check">
                <input
                  type="checkbox"
                  bind:checked={wrapTransaction}
                  onchange={() => void generatePreview()}
                />
                Wrap in <code>BEGIN; … COMMIT;</code>
              </label>
            {/if}
          </div>
        </aside>

        <!-- Right: Tabbed Migration SQL (with Section Jump) & Item Diff -->
        <section class="preview-pane">
          <div class="preview-head">
            <div class="preview-tabs">
              <button
                type="button"
                class={["ptab", rightTab === "sql" && "active"]}
                onclick={() => switchRightTab("sql")}
              >
                <span>Migration SQL</span>
                {#if preview}
                  <span class="meta">({preview.statementCount} stmts · {preview.durationMs ?? 0}ms)</span>
                {/if}
              </button>
              <button
                type="button"
                class={["ptab", rightTab === "diff" && "active"]}
                disabled={!activePath}
                onclick={() => switchRightTab("diff")}
              >
                <span>Item Diff</span>
              </button>
              {#if preview?.hasDestructive}
                <span class="danger-chip">DESTRUCTIVE</span>
              {/if}
            </div>

            <div class="preview-right-tools">
              {#if rightTab === "sql" && activeSection}
                <button
                  class="btn btn-ghost btn-xs"
                  type="button"
                  onclick={copyActiveSectionSQL}
                  title={`Copy SQL block for ${activeSection.path}`}
                >
                  <Icon name={copiedItem ? "check" : "copy"} size={12} />
                  <span>{copiedItem ? "Copied item" : "Copy item SQL"}</span>
                </button>
              {/if}
              {#if preview && preview.warnings.length > 0 && rightTab === "sql"}
                <button
                  class="warn-pill"
                  type="button"
                  onclick={() => (warningsExpanded = !warningsExpanded)}
                >
                  <Icon name="alert" size={11} />
                  <span>{preview.warnings.length} warning{preview.warnings.length > 1 ? "s" : ""}</span>
                </button>
              {/if}
            </div>
          </div>

          {#if rightTab === "sql"}
            {#if warningsExpanded && preview && preview.warnings.length > 0}
              <div class="warn-list">
                {#each preview.warnings as w}
                  <div class="warn-row"><Icon name="alert" size={11} /> <span>{w}</span></div>
                {/each}
              </div>
            {/if}

            <div
              class="sql-viewer"
              bind:this={sqlEl}
              bind:clientHeight={sqlViewportH}
              onscroll={(e) => (sqlScrollTop = e.currentTarget.scrollTop)}
            >
              {#if !preview && (scanning || generating)}
                <div class="empty">
                  <Icon name="refresh" size={14} class="spin" />
                  <span>{scanning ? "Scanning local repo against DB state…" : "Generating migration SQL…"}</span>
                </div>
              {:else if sqlRawLines.length === 0}
                <div class="empty">
                  {report && report.items.length > 0
                    ? "Check one or more drift items on the left to generate migration SQL."
                    : "No migration SQL needed — local repository is in sync with DB state."}
                </div>
              {:else}
                <div class="sql-canvas" style="height:{sqlRawLines.length * SQL_ROW_H}px">
                  {#each visibleSqlLines as ln (ln.num)}
                    <div
                      class={["sql-row", ln.inActive && "active-sec"]}
                      style="transform:translateY({ln.top}px)"
                    >
                      <span class="sql-ln">{ln.num}</span>
                      <span class="sql-code">
                        {#each ln.tokens as tok}{#if tok.kind === "plain"}{tok.text}{:else}<span class={`tok-${tok.kind}`}>{tok.text}</span>{/if}{/each}
                      </span>
                    </div>
                  {/each}
                </div>
              {/if}
            </div>
          {:else}
            <div class="diff-tab-wrap">
              <DiffViewer
                path={activePath}
                mode={itemDiffMode}
                content={itemDiffContent}
                loading={itemDiffLoading}
                onCopy={(t) => void copyToClipboard(t).then((ok) => ok && onToast("Copied SQL to clipboard"))}
              />
            </div>
          {/if}
        </section>
      </div>

      <footer class="modal-foot">
        <div class="export-row">
          <input
            class="input slug-input"
            placeholder="Migration name (e.g. feat_billing)"
            bind:value={exportSlug}
          />
          <button
            class="btn"
            type="button"
            disabled={!preview?.sql || exporting || guardBlocked}
            onclick={exportSQL}
          >
            <Icon name="download" size={13} />
            <span>{exporting ? "Saving…" : "Export .sql"}</span>
          </button>
          <span class="readonly-hint" title="DBX host.data:read is read-only. Copy or export SQL, run in DBX SQL Editor, then click Verify / Re-sync DB.">
            Run in DBX SQL Editor
          </span>
        </div>
        <div class="foot-right">
          <button
            class="btn"
            type="button"
            onclick={() => {
              onClose();
              onVerifyResync();
            }}
          >
            <Icon name="sync" size={13} />
            <span>Verify / Re-sync DB</span>
          </button>
          <button
            class="btn btn-primary"
            type="button"
            disabled={!preview?.sql || guardBlocked}
            onclick={copySQL}
          >
            <Icon name={copied ? "check" : "copy"} size={13} />
            <span>{copied ? "Copied SQL" : "Copy SQL Script"}</span>
          </button>
        </div>
      </footer>
    </div>
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.54);
    backdrop-filter: blur(2px);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 85;
    padding: 16px;
  }
  .modal {
    width: min(1160px, 96vw);
    height: min(780px, 92vh);
    display: flex;
    flex-direction: column;
    overflow: hidden;
    border-radius: var(--radius-lg);
    background: var(--surface-elevated);
    box-shadow: var(--shadow-modal);
  }
  .modal-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 9px 14px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .head-left {
    display: flex;
    align-items: center;
    gap: 10px;
  }
  .head-icon {
    width: 28px;
    height: 28px;
    border-radius: 7px;
    background: var(--accent-soft);
    color: var(--accent-fg);
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }
  .modal-head h2 {
    margin: 0;
    font-size: 13.5px;
    font-weight: 600;
  }
  .sub {
    margin: 1px 0 0;
    font-size: 11px;
    color: var(--fg-muted);
    font-variant-numeric: tabular-nums;
  }
  .sub code {
    font-family: var(--font-mono);
    font-size: 10.5px;
  }
  .head-actions {
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .thin-progress {
    height: 2px;
    width: 100%;
    background: var(--surface-2);
    overflow: hidden;
    flex-shrink: 0;
  }
  .thin-bar {
    height: 100%;
    width: 35%;
    background: var(--accent);
    animation: dbsync-deploy-slide 1s ease-in-out infinite;
  }
  @keyframes dbsync-deploy-slide {
    0% { transform: translateX(-100%); }
    100% { transform: translateX(320%); }
  }
  .guard-banner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 6px 14px;
    font-size: 11.5px;
    background: var(--warn-soft);
    color: var(--warn);
    border-bottom: 1px solid color-mix(in srgb, var(--warn) 30%, transparent);
    flex-shrink: 0;
  }
  .guard-banner.overridden {
    background: var(--danger-soft);
    color: var(--danger);
  }
  .guard-text {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .err-box {
    padding: 7px 14px;
    font-size: 11.5px;
    color: var(--danger);
    background: var(--danger-soft);
    border-bottom: 1px solid color-mix(in srgb, var(--danger) 25%, transparent);
    flex-shrink: 0;
  }
  .split {
    flex: 1;
    display: grid;
    grid-template-columns: minmax(320px, 400px) 1fr;
    min-height: 0;
  }
  .drift-pane {
    display: flex;
    flex-direction: column;
    min-height: 0;
    border-right: 1px solid var(--border);
    background: var(--surface-1);
  }
  .summary-row {
    display: flex;
    gap: 4px;
    padding: 8px 8px 5px;
    flex-shrink: 0;
  }
  .pill {
    flex: 1;
    border: 1px solid var(--border);
    background: transparent;
    color: var(--fg-muted);
    font-family: inherit;
    font-size: 11px;
    font-weight: 500;
    padding: 3px 6px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    font-variant-numeric: tabular-nums;
  }
  .pill.active {
    background: var(--accent-soft);
    border-color: var(--accent-border);
    color: var(--fg);
  }
  .pill.mod { color: var(--warn); }
  .pill.add { color: var(--ok); }
  .pill.del { color: var(--danger); }

  .filter-row {
    display: flex;
    gap: 5px;
    align-items: center;
    padding: 0 8px 6px;
    flex-shrink: 0;
  }
  .filter-input {
    flex: 1;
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

  .preset-row {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 4px 10px 6px;
    border-bottom: 1px solid var(--border);
    font-size: 11px;
    flex-shrink: 0;
  }
  .preset-label {
    color: var(--fg-subtle);
  }
  .link-btn {
    border: 0;
    background: transparent;
    color: var(--accent-fg);
    cursor: pointer;
    font-family: inherit;
    font-size: 11px;
    font-weight: 500;
    padding: 0;
  }
  .link-btn:hover {
    text-decoration: underline;
  }
  .safe-btn {
    color: var(--ok);
  }
  .sel-meta {
    margin-left: auto;
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-subtle);
    font-variant-numeric: tabular-nums;
  }

  .item-list {
    flex: 1;
    overflow: auto;
    padding: 4px;
    min-height: 0;
    position: relative;
  }
  .vlist-spacer {
    position: relative;
    width: 100%;
    transition: opacity 150ms ease;
  }
  .vlist-spacer.dimmed {
    opacity: 0.6;
  }
  .vrow-item {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 32px;
  }
  .phase-row {
    display: flex;
    align-items: center;
    gap: 5px;
    padding: 0 6px;
    border-radius: var(--radius-sm);
    background: color-mix(in srgb, var(--fg) 3%, transparent);
  }
  .phase-toggle {
    flex: 1;
    min-width: 0;
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    font-family: inherit;
    font-size: 11px;
    font-weight: 600;
    display: flex;
    align-items: center;
    gap: 5px;
    cursor: pointer;
    padding: 0;
    text-align: left;
  }
  .phase-name {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .phase-cnt {
    margin-left: auto;
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--fg-subtle);
    font-variant-numeric: tabular-nums;
  }

  .drift-row {
    display: flex;
    align-items: center;
    gap: 5px;
    padding: 0 6px 0 10px;
    border-radius: var(--radius-sm);
    border-left: 2px solid transparent;
  }
  .drift-row:hover {
    background: var(--surface-2);
  }
  .drift-row.focused {
    background: var(--accent-soft);
    border-left-color: var(--accent);
  }
  .drift-row.unchecked {
    opacity: 0.55;
  }
  .row-focus-btn {
    flex: 1;
    min-width: 0;
    height: 100%;
    border: 0;
    background: transparent;
    color: var(--fg);
    display: flex;
    align-items: center;
    gap: 6px;
    cursor: pointer;
    padding: 0;
    text-align: left;
    font-family: inherit;
  }
  .kind-dot {
    font-family: var(--font-mono);
    font-size: 11px;
    font-weight: 700;
    width: 12px;
    flex-shrink: 0;
  }
  .kind-dot.added { color: var(--ok); }
  .kind-dot.modified { color: var(--warn); }
  .kind-dot.deleted { color: var(--danger); }
  .item-name {
    font-family: var(--font-mono);
    font-size: 11.5px;
    font-weight: 600;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    flex-shrink: 1;
  }
  .item-dir {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--fg-subtle);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    flex: 1;
    min-width: 0;
  }
  .row-warn {
    color: var(--warn);
    display: inline-flex;
    flex-shrink: 0;
  }

  .opts-box {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 9px 10px;
    border-top: 1px solid var(--border);
    flex-shrink: 0;
  }
  .inline-check {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 11.5px;
    cursor: pointer;
  }
  .inline-check code {
    font-family: var(--font-mono);
    font-size: 10.5px;
  }

  /* Right Preview Pane */
  .preview-pane {
    display: flex;
    flex-direction: column;
    min-width: 0;
    min-height: 0;
    background: var(--bg);
  }
  .preview-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    height: 36px;
    padding: 0 10px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .preview-tabs {
    display: flex;
    align-items: center;
    gap: 4px;
  }
  .ptab {
    border: 0;
    border-bottom: 2px solid transparent;
    background: transparent;
    color: var(--fg-muted);
    font-family: inherit;
    font-size: 11.5px;
    font-weight: 500;
    height: 36px;
    padding: 0 8px;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 5px;
  }
  .ptab:hover:not(:disabled) {
    color: var(--fg);
  }
  .ptab:disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }
  .ptab.active {
    color: var(--accent-fg);
    border-bottom-color: var(--accent);
  }
  .meta {
    font-weight: 400;
    font-size: 10.5px;
    color: var(--fg-subtle);
    font-family: var(--font-mono);
  }
  .preview-right-tools {
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .warn-pill {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    border: 1px solid color-mix(in srgb, var(--warn) 35%, transparent);
    background: var(--warn-soft);
    color: var(--warn);
    font-family: inherit;
    font-size: 10.5px;
    font-weight: 600;
    padding: 2px 7px;
    border-radius: 999px;
    cursor: pointer;
  }
  .danger-chip {
    padding: 1px 6px;
    font-size: 9.5px;
    font-weight: 700;
    border-radius: 4px;
    background: var(--danger-soft);
    color: var(--danger);
  }
  .warn-list {
    padding: 6px 12px;
    font-size: 11px;
    background: var(--warn-soft);
    color: var(--warn);
    border-bottom: 1px solid color-mix(in srgb, var(--warn) 25%, transparent);
    max-height: 105px;
    overflow: auto;
    flex-shrink: 0;
    display: flex;
    flex-direction: column;
    gap: 3px;
  }
  .warn-row {
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .sql-viewer {
    flex: 1;
    overflow: auto;
    min-height: 0;
    position: relative;
    font-family: var(--font-mono);
    font-size: 12px;
    line-height: 19px;
    font-variant-numeric: tabular-nums;
  }
  .sql-canvas {
    position: relative;
    min-width: 100%;
    width: max-content;
  }
  .sql-row {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 19px;
    display: flex;
    border-left: 2px solid transparent;
  }
  .sql-row.active-sec {
    background: color-mix(in srgb, var(--accent) 9%, transparent);
    border-left-color: var(--accent);
  }
  .sql-ln {
    width: 46px;
    min-width: 46px;
    padding-right: 10px;
    text-align: right;
    color: var(--fg-subtle);
    border-right: 1px solid var(--border);
    user-select: none;
    flex-shrink: 0;
  }
  .sql-code {
    white-space: pre;
    padding: 0 14px 0 10px;
  }
  .diff-tab-wrap {
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
  }
  .empty {
    padding: 32px 16px;
    text-align: center;
    font-size: 12px;
    color: var(--fg-muted);
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 7px;
    font-family: var(--font-sans);
  }
  .modal-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 9px 14px;
    border-top: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
    flex-wrap: wrap;
  }
  .export-row,
  .foot-right {
    display: flex;
    align-items: center;
    gap: 8px;
  }
  .slug-input {
    width: 210px;
  }
  .readonly-hint {
    font-size: 11px;
    color: var(--fg-subtle);
    cursor: help;
  }
</style>
