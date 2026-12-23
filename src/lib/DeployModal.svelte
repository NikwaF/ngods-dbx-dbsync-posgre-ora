<script lang="ts">
  import Icon from "./Icon.svelte";
  import {
    invoke,
    type BranchGuardState,
    type DeployPreview,
    type DriftItem,
    type DriftReport,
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

  let scanning = $state(false);
  let generating = $state(false);
  let exporting = $state(false);
  let report = $state<DriftReport | null>(null);
  let branch = $state("");
  let branchGuard = $state<BranchGuardState | null>(null);
  let preview = $state<DeployPreview | null>(null);

  let filterText = $state("");
  let kindFilter = $state<"all" | "modified" | "added" | "deleted">("all");
  let selectedPaths = $state<Record<string, boolean>>({});
  let includeDrops = $state(false);
  let wrapTransaction = $state(true);
  let exportSlug = $state("");
  let overrideGuard = $state(false);
  let errMsg = $state("");
  let copied = $state(false);

  // Virtualization for drift items
  let listScrollTop = $state(0);
  let listViewportH = $state(360);
  const ITEM_ROW_H = 34;
  const OVERSCAN = 10;

  // Virtualization for SQL preview
  let sqlScrollTop = $state(0);
  let sqlViewportH = $state(420);
  const SQL_ROW_H = 19;

  let filteredItems = $derived.by<DriftItem[]>(() => {
    const items = report?.items || [];
    const q = filterText.trim().toLowerCase();
    return items.filter((it) => {
      if (kindFilter !== "all" && it.kind !== kindFilter) return false;
      if (q && !it.path.toLowerCase().includes(q) && !it.name.toLowerCase().includes(q)) return false;
      return true;
    });
  });

  const itemStart = $derived(Math.max(0, Math.floor(listScrollTop / ITEM_ROW_H) - OVERSCAN));
  const itemEnd = $derived(
    Math.min(filteredItems.length, Math.ceil((listScrollTop + listViewportH) / ITEM_ROW_H) + OVERSCAN),
  );
  const visibleItems = $derived(
    filteredItems.slice(itemStart, itemEnd).map((it, i) => ({
      it,
      top: (itemStart + i) * ITEM_ROW_H,
      parsed: parseObjectPath(it.path),
    })),
  );

  const selectedList = $derived(
    (report?.items || []).filter((it) => selectedPaths[it.path]).map((it) => it.path),
  );

  const guardBlocked = $derived(
    Boolean(branchGuard?.blocked && !branchGuard.warnOnly && !overrideGuard),
  );

  const sqlRawLines = $derived.by(() => {
    const raw = preview?.sql || "";
    if (!raw) return [];
    return raw.replace(/\r\n/g, "\n").split("\n");
  });

  const sqlStart = $derived(Math.max(0, Math.floor(sqlScrollTop / SQL_ROW_H) - 20));
  const sqlEnd = $derived(
    Math.min(sqlRawLines.length, Math.ceil((sqlScrollTop + sqlViewportH) / SQL_ROW_H) + 20),
  );
  const visibleSqlLines = $derived(
    sqlRawLines.slice(sqlStart, sqlEnd).map((text, i) => ({
      num: sqlStart + i + 1,
      top: (sqlStart + i) * SQL_ROW_H,
      tokens: tokenizeSqlLine(text),
    })),
  );

  let previewDebounce: ReturnType<typeof setTimeout> | undefined;
  let previewSeq = 0;

  $effect(() => {
    if (open && workspace) {
      filterText = "";
      kindFilter = "all";
      includeDrops = false;
      wrapTransaction = workspace.dialect === "postgres";
      overrideGuard = false;
      exportSlug = "";
      errMsg = "";
      preview = null;
      void scanDrift();
    }
  });

  $effect(() => {
    if (!open) return;
    function onKey(e: KeyboardEvent) {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  function schedulePreview(paths?: string[]) {
    clearTimeout(previewDebounce);
    const list = paths ?? selectedList;
    if (list.length === 0) {
      preview = null;
      return;
    }
    if (list.length > 200) return; // Let user click Regenerate explicitly for huge batches
    previewDebounce = setTimeout(() => void generatePreview(list), 200);
  }

  async function scanDrift() {
    if (!workspace) return;
    scanning = true;
    errMsg = "";
    try {
      const res = await invoke<{
        report: DriftReport;
        branch: string;
        branchGuard?: BranchGuardState | null;
      }>("dbsync/deploy/drift", { workspaceId: workspace.id }, 120000);
      report = res.report;
      branch = res.branch || "";
      branchGuard = res.branchGuard || null;
      const nextSel: Record<string, boolean> = {};
      for (const it of res.report.items || []) {
        nextSel[it.path] = true;
      }
      selectedPaths = nextSel;
      const keys = Object.keys(nextSel);
      if (keys.length > 0 && keys.length <= 200) {
        await generatePreview(keys);
      } else {
        preview = null;
      }
    } catch (e) {
      errMsg = String(e);
    } finally {
      scanning = false;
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
    generating = true;
    errMsg = "";
    try {
      const res = await invoke<{
        preview: DeployPreview;
        branchGuard?: BranchGuardState | null;
      }>(
        "dbsync/deploy/preview",
        {
          workspaceId: workspace.id,
          paths,
          includeDrops,
          wrapTransaction: workspace.dialect === "postgres" ? wrapTransaction : false,
        },
        120000,
      );
      if (req !== previewSeq) return;
      preview = res.preview;
      if (res.branchGuard) branchGuard = res.branchGuard;
    } catch (e) {
      if (req === previewSeq) errMsg = String(e);
    } finally {
      if (req === previewSeq) generating = false;
    }
  }

  function setAllVisible(checked: boolean) {
    const next = { ...selectedPaths };
    for (const it of filteredItems) {
      next[it.path] = checked;
    }
    selectedPaths = next;
    schedulePreview((report?.items || []).filter((it) => next[it.path]).map((it) => it.path));
  }

  function toggleItem(path: string, checked: boolean) {
    const next = { ...selectedPaths, [path]: checked };
    selectedPaths = next;
    schedulePreview((report?.items || []).filter((it) => next[it.path]).map((it) => it.path));
  }

  let copyTimer: ReturnType<typeof setTimeout> | undefined;
  async function copySQL() {
    if (!preview?.sql) return;
    try {
      const api = window.dbxPlugin as unknown as { copy?: (t: string) => Promise<void> };
      if (api?.copy) await api.copy(preview.sql);
      else await navigator.clipboard.writeText(preview.sql);
      copied = true;
      clearTimeout(copyTimer);
      copyTimer = setTimeout(() => (copied = false), 1500);
      onToast(`Copied deploy script (${preview.statementCount} statement(s)) to clipboard`);
    } catch (e) {
      onToast(`Copy failed: ${e}`, "err");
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
              {#if report}· {report.totalTracked.toLocaleString()} tracked ({report.durationMs}ms){/if}
            </p>
          </div>
        </div>
        <div class="head-actions">
          <button class="btn btn-ghost" type="button" disabled={scanning} onclick={scanDrift}>
            <Icon name="refresh" size={13} class={scanning ? "spin" : ""} />
            <span>{scanning ? "Scanning…" : "Rescan"}</span>
          </button>
          <button class="btn btn-ghost btn-icon" type="button" onclick={onClose} title="Close">
            <Icon name="x" size={15} />
          </button>
        </div>
      </header>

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
        <!-- Left: Virtualized Drift Items -->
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
            <button class="link-btn" type="button" onclick={() => setAllVisible(true)}>All</button>
            <button class="link-btn" type="button" onclick={() => setAllVisible(false)}>None</button>
          </div>

          <div
            class="item-list"
            bind:clientHeight={listViewportH}
            onscroll={(e) => (listScrollTop = e.currentTarget.scrollTop)}
          >
            {#if scanning}
              <div class="empty">
                <Icon name="refresh" size={14} class="spin" />
                <span>Scanning local files against DB state…</span>
              </div>
            {:else if !report || report.items.length === 0}
              <div class="empty">No local Git → DB drift detected. Local repo matches last synced DB snapshot.</div>
            {:else if filteredItems.length === 0}
              <div class="empty">No drift items match filter.</div>
            {:else}
              <div class="vlist-spacer" style="height:{filteredItems.length * ITEM_ROW_H}px">
                {#each visibleItems as { it, top, parsed } (it.path)}
                  <label class="drift-row vrow-item" style="transform:translateY({top}px)" title={it.reason || it.path}>
                    <input
                      type="checkbox"
                      checked={Boolean(selectedPaths[it.path])}
                      onchange={(e) => toggleItem(it.path, e.currentTarget.checked)}
                    />
                    <span class={["kind-dot", it.kind]}>
                      {it.kind === "added" ? "A" : it.kind === "modified" ? "M" : "D"}
                    </span>
                    <span class="item-text">
                      <span class="item-name">{parsed.name}</span>
                      <span class="item-dir">{parsed.dir}</span>
                    </span>
                    <span class={["type-chip", parsed.typeTone]}>{parsed.typeShort}</span>
                  </label>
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
            <button
              class="btn"
              type="button"
              disabled={generating || selectedList.length === 0}
              onclick={() => void generatePreview()}
            >
              <Icon name="refresh" size={12} class={generating ? "spin" : ""} />
              <span>{generating ? "Generating SQL…" : `Generate Preview (${selectedList.length})`}</span>
            </button>
          </div>
        </aside>

        <!-- Right: Virtualized Highlighted SQL Preview -->
        <section class="preview-pane">
          <div class="preview-head">
            <span class="preview-title">
              Migration SQL Preview
              {#if preview}
                <span class="meta">· {preview.statementCount} stmt(s) · {preview.filesIncluded.length} file(s)</span>
              {/if}
              {#if preview?.hasDestructive}
                <span class="danger-chip">DESTRUCTIVE</span>
              {/if}
            </span>
            <span class="readonly-hint" title="DBX host.data:read is read-only. Copy or export the script, execute in DBX SQL Editor, then click Verify / Re-sync DB.">
              Read-only Host API · Run in DBX SQL Editor
            </span>
          </div>

          {#if preview && preview.warnings.length > 0}
            <div class="warn-list">
              {#each preview.warnings.slice(0, 6) as w}
                <div class="warn-row"><Icon name="alert" size={12} /> <span>{w}</span></div>
              {/each}
              {#if preview.warnings.length > 6}
                <div class="warn-more">…and {preview.warnings.length - 6} more warning(s).</div>
              {/if}
            </div>
          {/if}

          <div
            class="sql-viewer"
            bind:clientHeight={sqlViewportH}
            onscroll={(e) => (sqlScrollTop = e.currentTarget.scrollTop)}
          >
            {#if generating}
              <div class="empty"><Icon name="refresh" size={14} class="spin" /> Generating migration SQL…</div>
            {:else if sqlRawLines.length === 0}
              <div class="empty">
                {selectedList.length > 200
                  ? `${selectedList.length} objects selected. Click "Generate Preview" to assemble SQL.`
                  : "Select drift items on the left to generate migration SQL."}
              </div>
            {:else}
              <div class="sql-canvas" style="height:{sqlRawLines.length * SQL_ROW_H}px">
                {#each visibleSqlLines as ln (ln.num)}
                  <div class="sql-row" style="transform:translateY({ln.top}px)">
                    <span class="sql-ln">{ln.num}</span>
                    <span class="sql-code">
                      {#each ln.tokens as tok}{#if tok.kind === "plain"}{tok.text}{:else}<span class={`tok-${tok.kind}`}>{tok.text}</span>{/if}{/each}
                    </span>
                  </div>
                {/each}
              </div>
            {/if}
          </div>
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
    width: min(1140px, 96vw);
    height: min(760px, 92vh);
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
    padding: 10px 14px;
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
    grid-template-columns: minmax(300px, 380px) 1fr;
    min-height: 0;
  }
  .drift-pane {
    display: flex;
    flex-direction: column;
    min-height: 0;
    border-right: 1px solid var(--border);
  }
  .summary-row {
    display: flex;
    gap: 4px;
    padding: 8px 8px 4px;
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
    gap: 6px;
    align-items: center;
    padding: 4px 8px 8px;
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
  }
  .filter-input {
    flex: 1;
  }
  .link-btn {
    border: 0;
    background: transparent;
    color: var(--accent-fg);
    cursor: pointer;
    font-family: inherit;
    font-size: 11px;
    padding: 2px 4px;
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
  }
  .vrow-item {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 34px;
  }
  .drift-row {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 0 6px;
    border-radius: var(--radius-sm);
    cursor: pointer;
  }
  .drift-row:hover {
    background: var(--surface-2);
  }
  .kind-dot {
    font-family: var(--font-mono);
    font-size: 11px;
    font-weight: 700;
    width: 13px;
    flex-shrink: 0;
  }
  .kind-dot.added { color: var(--ok); }
  .kind-dot.modified { color: var(--warn); }
  .kind-dot.deleted { color: var(--danger); }
  .item-text {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    line-height: 1.25;
  }
  .item-name {
    font-family: var(--font-mono);
    font-size: 11.5px;
    font-weight: 600;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .item-dir {
    font-family: var(--font-mono);
    font-size: 10px;
    color: var(--fg-subtle);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .opts-box {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 10px;
    border-top: 1px solid var(--border);
    background: var(--surface-1);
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
    height: 34px;
    padding: 0 12px;
    font-size: 11.5px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .preview-title {
    font-weight: 600;
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
  .meta {
    font-weight: 400;
    font-size: 11px;
    color: var(--fg-muted);
  }
  .readonly-hint {
    font-size: 10.5px;
    color: var(--fg-subtle);
    cursor: help;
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
    max-height: 82px;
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
  .warn-more {
    opacity: 0.8;
    padding-left: 18px;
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
  .empty {
    padding: 28px 16px;
    text-align: center;
    font-size: 12px;
    color: var(--fg-muted);
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 6px;
    font-family: var(--font-sans);
  }
  .modal-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 10px 14px;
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
    width: 220px;
  }
</style>
