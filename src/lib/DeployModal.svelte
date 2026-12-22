<script lang="ts">
  import {
    invoke,
    type BranchGuardState,
    type DeployPreview,
    type DriftItem,
    type DriftReport,
    type WorkspaceMapping,
  } from "./api";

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

  let filteredItems = $derived.by<DriftItem[]>(() => {
    const items = report?.items || [];
    const q = filterText.trim().toLowerCase();
    return items.filter((it) => {
      if (kindFilter !== "all" && it.kind !== kindFilter) return false;
      if (q && !it.path.toLowerCase().includes(q) && !it.name.toLowerCase().includes(q)) return false;
      return true;
    });
  });

  const selectedList = $derived(
    (report?.items || []).filter((it) => selectedPaths[it.path]).map((it) => it.path),
  );

  const guardBlocked = $derived(
    Boolean(branchGuard?.blocked && !branchGuard.warnOnly && !overrideGuard),
  );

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
      if (res.report.items.length > 0) {
        await generatePreview(Object.keys(nextSel));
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
      preview = res.preview;
      if (res.branchGuard) branchGuard = res.branchGuard;
    } catch (e) {
      errMsg = String(e);
    } finally {
      generating = false;
    }
  }

  function setAllVisible(checked: boolean) {
    const next = { ...selectedPaths };
    for (const it of filteredItems) {
      next[it.path] = checked;
    }
    selectedPaths = next;
  }

  function toggleItem(path: string, checked: boolean) {
    selectedPaths = { ...selectedPaths, [path]: checked };
  }

  async function copySQL() {
    if (!preview?.sql) return;
    try {
      const api = window.dbxPlugin as unknown as { copy?: (t: string) => Promise<void> };
      if (api.copy) {
        await api.copy(preview.sql);
      } else {
        await navigator.clipboard.writeText(preview.sql);
      }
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
    <div class="modal dbx-card" role="dialog" aria-modal="true" aria-label="2-Way Deploy Preview">
      <header class="modal-head">
        <div>
          <h2>Deploy Drift (Git → DB)</h2>
          <p class="sub">
            {workspace.name} · <code>{workspace.dialect}</code> · env <code>{workspace.environment}</code>
            {#if branch}· branch <code>{branch}</code>{/if}
          </p>
        </div>
        <div class="head-actions">
          <button class="dbx-btn dbx-btn--ghost" type="button" disabled={scanning} onclick={scanDrift}>
            {scanning ? "Scanning…" : "↻ Rescan"}
          </button>
          <button class="dbx-btn dbx-btn--ghost" type="button" onclick={onClose}>✕</button>
        </div>
      </header>

      <div class="readonly-banner">
        <strong>Read-only Host API:</strong> DBX <code>host.data:read</code> blocks plugins from executing write DDL directly.
        Review &amp; copy/export the generated migration script, run it in a <strong>DBX SQL Editor</strong> tab, then click
        <strong>Verify / Re-sync DB</strong> (or let <code>● Live</code> sync reconcile automatically).
      </div>

      {#if branchGuard?.blocked}
        <div class={["guard-banner", overrideGuard && "overridden"]}>
          <span>
            🛡 <strong>Branch-Env Guard:</strong> workspace env <code>{branchGuard.env}</code> is protected on branch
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
        <!-- Left: drift items -->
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
            <input class="dbx-input" placeholder="Filter drift files…" bind:value={filterText} />
            <button class="mini-btn" type="button" onclick={() => setAllVisible(true)}>All</button>
            <button class="mini-btn" type="button" onclick={() => setAllVisible(false)}>None</button>
          </div>

          <div class="item-list">
            {#if scanning}
              <div class="empty">Scanning {report?.totalTracked?.toLocaleString() || "tracked"} local files against DB state…</div>
            {:else if !report || report.items.length === 0}
              <div class="empty">No local Git → DB drift detected. Local repo matches last synced DB snapshot.</div>
            {:else if filteredItems.length === 0}
              <div class="empty">No drift items match filter.</div>
            {:else}
              {#each filteredItems.slice(0, 400) as it (it.path)}
                <label class="drift-row" title={it.reason || it.path}>
                  <input
                    type="checkbox"
                    checked={Boolean(selectedPaths[it.path])}
                    onchange={(e) => toggleItem(it.path, e.currentTarget.checked)}
                  />
                  <span class={["kind-dot", it.kind]}>
                    {it.kind === "added" ? "A" : it.kind === "modified" ? "M" : "D"}
                  </span>
                  <span class="path-txt">{it.path}</span>
                  <span class="type-tag">{it.type}</span>
                </label>
              {/each}
              {#if filteredItems.length > 400}
                <div class="empty">Showing first 400 of {filteredItems.length.toLocaleString()} items. Filter to narrow.</div>
              {/if}
            {/if}
          </div>

          <div class="opts-box">
            <label class="inline-check">
              <input
                type="checkbox"
                bind:checked={includeDrops}
                onchange={() => generatePreview()}
              />
              Include destructive <code>DROP</code> statements
            </label>
            {#if workspace.dialect === "postgres"}
              <label class="inline-check">
                <input
                  type="checkbox"
                  bind:checked={wrapTransaction}
                  onchange={() => generatePreview()}
                />
                Wrap in <code>BEGIN; … COMMIT;</code>
              </label>
            {/if}
            <button
              class="dbx-btn"
              type="button"
              disabled={generating || selectedList.length === 0}
              onclick={() => generatePreview()}
            >
              {generating ? "Generating SQL…" : `Regenerate Preview (${selectedList.length})`}
            </button>
          </div>
        </aside>

        <!-- Right: SQL preview -->
        <section class="preview-pane">
          <div class="preview-head">
            <span>
              Migration Script Preview
              {#if preview}
                <span class="meta">· {preview.statementCount} statement(s) · {preview.filesIncluded.length} file(s)</span>
              {/if}
              {#if preview?.hasDestructive}
                <span class="danger-chip">DESTRUCTIVE</span>
              {/if}
            </span>
            {#if report}
              <span class="meta">Scanned {report.totalTracked.toLocaleString()} tracked in {report.durationMs}ms</span>
            {/if}
          </div>

          {#if preview && preview.warnings.length > 0}
            <div class="warn-list">
              {#each preview.warnings.slice(0, 6) as w}
                <div>⚠ {w}</div>
              {/each}
              {#if preview.warnings.length > 6}
                <div>…and {preview.warnings.length - 6} more warning(s).</div>
              {/if}
            </div>
          {/if}

          <textarea
            class="sql-box"
            readonly
            value={preview?.sql || "-- Select drift items and click Regenerate Preview to generate SQL."}
          ></textarea>
        </section>
      </div>

      <footer class="modal-foot">
        <div class="export-row">
          <input
            class="dbx-input slug-input"
            placeholder="Migration name (e.g. feat_billing)"
            bind:value={exportSlug}
          />
          <button
            class="dbx-btn"
            type="button"
            disabled={!preview?.sql || exporting || guardBlocked}
            onclick={exportSQL}
          >
            {exporting ? "Saving…" : "Export .sql"}
          </button>
        </div>
        <div class="foot-right">
          <button
            class="dbx-btn"
            type="button"
            onclick={() => {
              onClose();
              onVerifyResync();
            }}
          >
            Verify / Re-sync DB
          </button>
          <button
            class="dbx-btn dbx-btn--primary"
            type="button"
            disabled={!preview?.sql || guardBlocked}
            onclick={copySQL}
          >
            Copy SQL Script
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
    background: rgba(0, 0, 0, 0.52);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 85;
    padding: 16px;
  }
  .modal {
    width: min(1120px, 96vw);
    height: min(760px, 92vh);
    display: flex;
    flex-direction: column;
    padding: 0;
    overflow: hidden;
    border-radius: 10px;
    background: var(--color-background, #18181b);
    box-shadow: 0 24px 64px rgba(0, 0, 0, 0.45);
  }
  .modal-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 12px 16px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 12%, transparent);
    flex-shrink: 0;
  }
  .modal-head h2 {
    margin: 0;
    font-size: 15px;
  }
  .sub {
    margin: 2px 0 0;
    font-size: 11.5px;
    opacity: 0.72;
  }
  .head-actions {
    display: flex;
    gap: 6px;
  }
  .readonly-banner {
    padding: 7px 14px;
    font-size: 11.5px;
    line-height: 1.45;
    background: color-mix(in srgb, #3b82f6 11%, transparent);
    border-bottom: 1px solid color-mix(in srgb, #3b82f6 22%, transparent);
    flex-shrink: 0;
  }
  .guard-banner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 7px 14px;
    font-size: 11.5px;
    background: rgba(245, 158, 11, 0.14);
    color: #f59e0b;
    border-bottom: 1px solid rgba(245, 158, 11, 0.3);
    flex-shrink: 0;
  }
  .guard-banner.overridden {
    background: rgba(239, 68, 68, 0.14);
    color: #f87171;
  }
  .err-box {
    padding: 7px 14px;
    font-size: 12px;
    color: #ef4444;
    background: rgba(220, 38, 38, 0.14);
    border-bottom: 1px solid rgba(220, 38, 38, 0.25);
    flex-shrink: 0;
  }
  .split {
    flex: 1;
    display: grid;
    grid-template-columns: minmax(290px, 380px) 1fr;
    min-height: 0;
  }
  .drift-pane {
    display: flex;
    flex-direction: column;
    min-height: 0;
    border-right: 1px solid color-mix(in srgb, currentColor 12%, transparent);
  }
  .summary-row {
    display: flex;
    gap: 4px;
    padding: 8px 8px 4px;
    flex-shrink: 0;
  }
  .pill {
    flex: 1;
    border: 1px solid color-mix(in srgb, currentColor 15%, transparent);
    background: transparent;
    color: inherit;
    font-size: 11px;
    padding: 3px 6px;
    border-radius: 5px;
    cursor: pointer;
  }
  .pill.active {
    background: color-mix(in srgb, #3b82f6 20%, transparent);
    border-color: #3b82f6;
  }
  .pill.mod { color: #f59e0b; }
  .pill.add { color: #22c55e; }
  .pill.del { color: #ef4444; }
  .filter-row {
    display: flex;
    gap: 6px;
    align-items: center;
    padding: 4px 8px 8px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 10%, transparent);
    flex-shrink: 0;
  }
  .filter-row .dbx-input {
    flex: 1;
    font-size: 12px;
    padding: 4px 8px;
  }
  .mini-btn {
    border: 0;
    background: transparent;
    color: #60a5fa;
    cursor: pointer;
    font-size: 11px;
    padding: 2px 4px;
  }
  .item-list {
    flex: 1;
    overflow: auto;
    padding: 4px;
    min-height: 0;
  }
  .drift-row {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 6px;
    border-radius: 5px;
    font-size: 11.5px;
    cursor: pointer;
  }
  .drift-row:hover {
    background: color-mix(in srgb, currentColor 6%, transparent);
  }
  .kind-dot {
    font-family: ui-monospace, monospace;
    font-weight: 700;
    width: 14px;
    flex-shrink: 0;
  }
  .kind-dot.added { color: #22c55e; }
  .kind-dot.modified { color: #f59e0b; }
  .kind-dot.deleted { color: #ef4444; }
  .path-txt {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-family: ui-monospace, monospace;
  }
  .type-tag {
    font-size: 9px;
    opacity: 0.55;
    text-transform: uppercase;
    flex-shrink: 0;
  }
  .empty {
    padding: 20px 12px;
    text-align: center;
    font-size: 12px;
    opacity: 0.65;
  }
  .opts-box {
    display: flex;
    flex-direction: column;
    gap: 6px;
    padding: 10px;
    border-top: 1px solid color-mix(in srgb, currentColor 12%, transparent);
    font-size: 12px;
    flex-shrink: 0;
  }
  .inline-check {
    display: flex;
    align-items: center;
    gap: 6px;
    font-size: 11.5px;
    cursor: pointer;
  }
  .preview-pane {
    display: flex;
    flex-direction: column;
    min-width: 0;
    min-height: 0;
  }
  .preview-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 8px 12px;
    font-size: 12px;
    font-weight: 600;
    border-bottom: 1px solid color-mix(in srgb, currentColor 10%, transparent);
    flex-shrink: 0;
  }
  .meta {
    font-weight: 400;
    font-size: 11px;
    opacity: 0.65;
  }
  .danger-chip {
    margin-left: 6px;
    padding: 1px 6px;
    font-size: 10px;
    border-radius: 4px;
    background: rgba(239, 68, 68, 0.18);
    color: #ef4444;
  }
  .warn-list {
    padding: 6px 12px;
    font-size: 11px;
    line-height: 1.45;
    background: rgba(245, 158, 11, 0.1);
    color: #fbbf24;
    border-bottom: 1px solid rgba(245, 158, 11, 0.2);
    max-height: 88px;
    overflow: auto;
    flex-shrink: 0;
  }
  .sql-box {
    flex: 1;
    width: 100%;
    border: 0;
    outline: none;
    resize: none;
    padding: 12px;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    line-height: 1.5;
    background: color-mix(in srgb, var(--color-background, Canvas) 94%, black);
    color: inherit;
  }
  .modal-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 10px 14px;
    border-top: 1px solid color-mix(in srgb, currentColor 12%, transparent);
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
    font-size: 12px;
    padding: 5px 8px;
  }
</style>
