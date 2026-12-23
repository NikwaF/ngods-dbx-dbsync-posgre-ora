<script lang="ts">
  import Icon from "./Icon.svelte";
  import { invoke, type ContentHit, type FuzzyMatch } from "./api";
  import { formatTypeLabel, parseObjectPath } from "./pathUtils";
  import { tokenizeSqlLine } from "./sqlHighlight";

  interface Props {
    open: boolean;
    workspaceId: string;
    onClose: () => void;
    onSelectPath: (path: string) => void;
    onToast?: (msg: string, kind?: "ok" | "err" | "warn") => void;
  }

  let { open, workspaceId, onClose, onSelectPath, onToast }: Props = $props();

  let mode = $state<"objects" | "content">("objects");
  let query = $state("");
  let typeFilter = $state("");
  let matches = $state<FuzzyMatch[]>([]);
  let totalSize = $state(0);
  let typeCounts = $state<Record<string, number>>({});
  let hits = $state<ContentHit[]>([]);
  let truncated = $state(false);
  let activeIndex = $state(0);
  let loading = $state(false);

  let inputEl = $state<HTMLInputElement | null>(null);
  let resultsEl = $state<HTMLDivElement | null>(null);
  let scrollTop = $state(0);
  let viewportH = $state(380);

  // Live SQL preview state + LRU cache (32 files) for 0ms repeat peek
  let previewPath = $state("");
  let previewLine = $state(0);
  let previewContent = $state("");
  let previewLoading = $state(false);
  let copied = $state(false);
  const previewCache = new Map<string, string>();

  let debounceTimer: ReturnType<typeof setTimeout> | undefined;
  let previewTimer: ReturnType<typeof setTimeout> | undefined;
  let searchSeq = 0;
  let previewSeq = 0;

  const TYPE_ORDER = [
    "tables",
    "views",
    "materialized_views",
    "procedures",
    "functions",
    "packages",
    "package_bodies",
    "indexes",
    "triggers",
    "sequences",
    "types",
  ];

  const availableTypeChips = $derived.by(() => {
    const entries: Array<{ type: string; label: string; count: number }> = [];
    for (const t of TYPE_ORDER) {
      const c = typeCounts[t] || 0;
      if (c > 0) entries.push({ type: t, label: formatTypeLabel(t), count: c });
    }
    return entries;
  });

  const OBJ_ROW_H = 38;
  const HIT_ROW_H = 52;
  const OVERSCAN = 10;

  const rowH = $derived(mode === "objects" ? OBJ_ROW_H : HIT_ROW_H);
  const totalRows = $derived(mode === "objects" ? matches.length : hits.length);
  const vStart = $derived(Math.max(0, Math.floor(scrollTop / rowH) - OVERSCAN));
  const vEnd = $derived(Math.min(totalRows, Math.ceil((scrollTop + viewportH) / rowH) + OVERSCAN));
  const visibleMatches = $derived(
    matches.slice(vStart, vEnd).map((m, i) => ({
      m,
      idx: vStart + i,
      top: (vStart + i) * OBJ_ROW_H,
      parsed: parseObjectPath(m.item.path),
    })),
  );
  const visibleHits = $derived(
    hits.slice(vStart, vEnd).map((h, i) => ({
      h,
      idx: vStart + i,
      top: (vStart + i) * HIT_ROW_H,
      parsed: parseObjectPath(h.path),
    })),
  );

  const activeTarget = $derived.by(() => {
    if (mode === "objects") {
      const chosen = matches[activeIndex];
      return chosen ? { path: chosen.item.path, line: 0 } : null;
    }
    const chosen = hits[activeIndex];
    return chosen ? { path: chosen.path, line: chosen.lineNumber } : null;
  });

  const previewLines = $derived.by(() => {
    if (!previewContent) return [];
    const raw = previewContent.replace(/\r\n/g, "\n").split("\n");
    const capped = raw.slice(0, 260);
    return capped.map((text, idx) => ({
      num: idx + 1,
      tokens: tokenizeSqlLine(text),
      isHit: previewLine > 0 && idx + 1 === previewLine,
    }));
  });

  function ensureActiveVisible() {
    if (!resultsEl) return;
    const itemTop = activeIndex * rowH;
    const itemBottom = itemTop + rowH;
    if (itemTop < resultsEl.scrollTop) {
      resultsEl.scrollTop = itemTop;
    } else if (itemBottom > resultsEl.scrollTop + resultsEl.clientHeight) {
      resultsEl.scrollTop = itemBottom - resultsEl.clientHeight;
    }
  }

  $effect(() => {
    if (open) {
      query = "";
      typeFilter = "";
      activeIndex = 0;
      previewCache.clear();
      setTimeout(() => inputEl?.focus(), 10);
      void runSearch("", "objects", "");
    }
  });

  // Trigger debounced live preview when active selection changes
  $effect(() => {
    if (!open || !workspaceId) return;
    const target = activeTarget;
    clearTimeout(previewTimer);
    if (!target) {
      previewPath = "";
      previewContent = "";
      previewLine = 0;
      previewLoading = false;
      return;
    }
    previewPath = target.path;
    previewLine = target.line;
    const cached = previewCache.get(target.path);
    if (cached !== undefined) {
      previewContent = cached;
      previewLoading = false;
      return;
    }
    previewLoading = true;
    const req = ++previewSeq;
    previewTimer = setTimeout(async () => {
      try {
        const res = await invoke<{ content: string }>("dbsync/file/read", {
          workspaceId,
          path: target.path,
        });
        const text = res.content || "";
        previewCache.set(target.path, text);
        if (previewCache.size > 32) {
          const oldest = previewCache.keys().next().value;
          if (oldest) previewCache.delete(oldest);
        }
        if (req === previewSeq) {
          previewContent = text;
        }
      } catch {
        if (req === previewSeq) previewContent = "";
      } finally {
        if (req === previewSeq) previewLoading = false;
      }
    }, 65);
  });

  function scheduleSearch(nextQuery: string, nextMode: "objects" | "content", nextType = typeFilter) {
    clearTimeout(debounceTimer);
    const delay = nextMode === "objects" ? 35 : 180;
    debounceTimer = setTimeout(() => void runSearch(nextQuery, nextMode, nextType), delay);
  }

  async function runSearch(q: string, m: "objects" | "content", tf: string) {
    if (!workspaceId) return;
    const req = ++searchSeq;
    loading = true;
    try {
      if (m === "objects") {
        const res = await invoke<{
          matches: FuzzyMatch[];
          totalSize: number;
          typeCounts?: Record<string, number>;
        }>("dbsync/fuzzy/search", { workspaceId, query: q, typeFilter: tf, limit: 500 });
        if (req !== searchSeq) return;
        matches = res.matches || [];
        totalSize = res.totalSize || 0;
        if (res.typeCounts) typeCounts = res.typeCounts;
        activeIndex = 0;
        if (resultsEl) resultsEl.scrollTop = 0;
      } else {
        if (!q.trim()) {
          if (req !== searchSeq) return;
          hits = [];
          truncated = false;
          return;
        }
        const res = await invoke<{ hits: ContentHit[]; truncated: boolean }>(
          "dbsync/fuzzy/content",
          { workspaceId, query: q, maxHits: 300 },
        );
        if (req !== searchSeq) return;
        hits = res.hits || [];
        truncated = Boolean(res.truncated);
        activeIndex = 0;
        if (resultsEl) resultsEl.scrollTop = 0;
      }
    } finally {
      if (req === searchSeq) loading = false;
    }
  }

  function segmentsFor(path: string, positions?: number[]): Array<{ text: string; hit: boolean }> {
    if (!positions || positions.length === 0) return [{ text: path, hit: false }];
    const posSet = new Set(positions);
    const out: Array<{ text: string; hit: boolean }> = [];
    for (let i = 0; i < path.length; i++) {
      const hit = posSet.has(i);
      const last = out[out.length - 1];
      if (last && last.hit === hit) last.text += path[i];
      else out.push({ text: path[i], hit });
    }
    return out;
  }

  function pickCurrent() {
    if (!activeTarget) return;
    onSelectPath(activeTarget.path);
    onClose();
  }

  let copyTimer: ReturnType<typeof setTimeout> | undefined;
  async function copyPreviewSQL() {
    if (!previewContent) return;
    try {
      const api = window.dbxPlugin as unknown as { copy?: (t: string) => Promise<void> };
      if (api?.copy) await api.copy(previewContent);
      else await navigator.clipboard.writeText(previewContent);
      copied = true;
      clearTimeout(copyTimer);
      copyTimer = setTimeout(() => (copied = false), 1400);
      onToast?.(`Copied SQL for ${parseObjectPath(previewPath).name}`);
    } catch (e) {
      onToast?.(`Copy failed: ${e}`, "err");
    }
  }

  function handleKeydown(e: KeyboardEvent) {
    const count = mode === "objects" ? matches.length : hits.length;
    if (e.key === "Escape") {
      e.preventDefault();
      onClose();
    } else if (e.key === "ArrowDown") {
      e.preventDefault();
      if (count > 0) {
        activeIndex = (activeIndex + 1) % count;
        ensureActiveVisible();
      }
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      if (count > 0) {
        activeIndex = (activeIndex - 1 + count) % count;
        ensureActiveVisible();
      }
    } else if (e.key === "Enter") {
      e.preventDefault();
      pickCurrent();
    } else if (e.key === "Tab") {
      e.preventDefault();
      mode = mode === "objects" ? "content" : "objects";
      void runSearch(query, mode, typeFilter);
    } else if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "c") {
      const sel = window.getSelection()?.toString();
      if (!sel && previewContent) {
        e.preventDefault();
        void copyPreviewSQL();
      }
    }
  }

  let backdropMouseDown = false;
</script>

{#if open}
  <div
    class="backdrop"
    role="presentation"
    onmousedown={(e) => {
      backdropMouseDown = e.target === e.currentTarget;
    }}
    onclick={(e) => {
      if (backdropMouseDown && e.target === e.currentTarget) onClose();
      backdropMouseDown = false;
    }}
  >
    <div class="palette" role="dialog" aria-modal="true" aria-label="Fuzzy Finder">
      <div class="search-row">
        <span class="search-icon"><Icon name="search" size={15} /></span>
        <input
          bind:this={inputEl}
          class="search-input"
          type="text"
          placeholder={mode === "objects"
            ? "Find database object (e.g. mcg pro emp)…"
            : "Search inside synced .sql files…"}
          bind:value={query}
          oninput={() => scheduleSearch(query, mode, typeFilter)}
          onkeydown={handleKeydown}
        />
        <div class="mode-switch">
          <button
            type="button"
            class={["mode-btn", mode === "objects" && "active"]}
            onclick={() => {
              mode = "objects";
              void runSearch(query, "objects", typeFilter);
              inputEl?.focus();
            }}
          >
            Objects <span class="cnt">{totalSize.toLocaleString()}</span>
          </button>
          <button
            type="button"
            class={["mode-btn", mode === "content" && "active"]}
            onclick={() => {
              mode = "content";
              void runSearch(query, "content", typeFilter);
              inputEl?.focus();
            }}
          >
            SQL Text
          </button>
        </div>
      </div>

      {#if mode === "objects" && availableTypeChips.length > 0}
        <div class="type-bar">
          <button
            type="button"
            class={["filter-chip", typeFilter === "" && "active"]}
            onclick={() => {
              typeFilter = "";
              void runSearch(query, "objects", "");
              inputEl?.focus();
            }}
          >
            All <span class="cnt">{totalSize.toLocaleString()}</span>
          </button>
          {#each availableTypeChips as chip (chip.type)}
            <button
              type="button"
              class={["filter-chip", typeFilter === chip.type && "active"]}
              onclick={() => {
                typeFilter = typeFilter === chip.type ? "" : chip.type;
                void runSearch(query, "objects", typeFilter);
                inputEl?.focus();
              }}
            >
              {chip.label} <span class="cnt">{chip.count.toLocaleString()}</span>
            </button>
          {/each}
        </div>
      {/if}

      <div class="body-split">
        <!-- Left: Virtualized matches -->
        <div
          class="results"
          bind:this={resultsEl}
          bind:clientHeight={viewportH}
          onscroll={(e) => (scrollTop = e.currentTarget.scrollTop)}
        >
          {#if loading && mode === "content"}
            <div class="empty"><Icon name="refresh" size={14} class="spin" /> Searching SQL files…</div>
          {:else if mode === "objects"}
            {#if matches.length === 0}
              <div class="empty">No matching objects. Run Sync Now to populate the index.</div>
            {:else}
              <div class="vlist-spacer" style="height:{matches.length * OBJ_ROW_H}px">
                {#each visibleMatches as { m, idx, top, parsed } (m.item.key)}
                  <button
                    type="button"
                    class={["row", "vrow-obj", idx === activeIndex && "selected"]}
                    style="transform:translateY({top}px)"
                    onmouseenter={() => (activeIndex = idx)}
                    onclick={() => {
                      onSelectPath(m.item.path);
                      onClose();
                    }}
                  >
                    <span class={["type-chip", parsed.typeTone]}>{parsed.typeShort}</span>
                    <span class="row-text">
                      <span class="row-name">{parsed.name}</span>
                      <span class="row-path">
                        {#each segmentsFor(m.item.path, m.positions) as seg}
                          {#if seg.hit}<mark>{seg.text}</mark>{:else}{seg.text}{/if}
                        {/each}
                      </span>
                    </span>
                  </button>
                {/each}
              </div>
            {/if}
          {:else if !query.trim()}
            <div class="empty">Type a table, column, or keyword to scan all synced .sql files in parallel.</div>
          {:else if hits.length === 0}
            <div class="empty">No SQL content matches found.</div>
          {:else}
            <div class="vlist-spacer" style="height:{hits.length * HIT_ROW_H}px">
              {#each visibleHits as { h, idx, top, parsed } (`${h.path}:${h.lineNumber}`)}
                <button
                  type="button"
                  class={["row", "content-row", "vrow-hit", idx === activeIndex && "selected"]}
                  style="transform:translateY({top}px)"
                  onmouseenter={() => (activeIndex = idx)}
                  onclick={() => {
                    onSelectPath(h.path);
                    onClose();
                  }}
                >
                  <div class="hit-top">
                    <span class={["type-chip", parsed.typeTone]}>{parsed.typeShort}</span>
                    <span class="row-name">{parsed.name}</span>
                    <span class="ln">:{h.lineNumber}</span>
                  </div>
                  <div class="hit-line">{h.line}</div>
                </button>
              {/each}
            </div>
            {#if truncated}
              <div class="empty">Showing first {hits.length} matches. Narrow your query for more precision.</div>
            {/if}
          {/if}
        </div>

        <!-- Right: Live SQL preview -->
        <div class="preview-pane">
          <div class="preview-head">
            {#if previewPath}
              <span class="preview-title" title={previewPath}>{previewPath}</span>
              <div class="preview-actions">
                <button
                  class="btn btn-ghost btn-xs"
                  type="button"
                  disabled={!previewContent}
                  onclick={copyPreviewSQL}
                >
                  <Icon name={copied ? "check" : "copy"} size={12} />
                  <span>{copied ? "Copied" : "Copy"}</span>
                </button>
                <button class="btn btn-primary btn-xs" type="button" onclick={pickCurrent}>
                  Open
                </button>
              </div>
            {:else}
              <span class="preview-muted">SQL Preview</span>
            {/if}
          </div>
          <div class="preview-body">
            {#if previewLoading}
              <div class="empty">Loading preview…</div>
            {:else if !previewPath}
              <div class="empty">Highlight an object to peek its DDL.</div>
            {:else if previewLines.length === 0}
              <div class="empty">File is empty or unreadable.</div>
            {:else}
              <div class="sql-lines">
                {#each previewLines as ln (ln.num)}
                  <div class={["sql-line", ln.isHit && "hit-line-hl"]}>
                    <span class="sql-ln">{ln.num}</span>
                    <span class="sql-code">
                      {#each ln.tokens as tok}{#if tok.kind === "plain"}{tok.text}{:else}<span class={`tok-${tok.kind}`}>{tok.text}</span>{/if}{/each}
                    </span>
                  </div>
                {/each}
              </div>
            {/if}
          </div>
        </div>
      </div>

      <footer class="hint-row">
        <span><span class="kbd">↑↓</span> navigate</span>
        <span><span class="kbd">Enter</span> open</span>
        <span><span class="kbd">Ctrl+C</span> copy SQL</span>
        <span><span class="kbd">Tab</span> Objects / SQL Text</span>
        <span><span class="kbd">Esc</span> close</span>
      </footer>
    </div>
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.52);
    backdrop-filter: blur(2px);
    display: flex;
    justify-content: center;
    align-items: flex-start;
    padding-top: 6vh;
    z-index: 80;
  }
  .palette {
    width: min(940px, 95vw);
    height: min(620px, 82vh);
    display: flex;
    flex-direction: column;
    overflow: hidden;
    border-radius: var(--radius-lg);
    box-shadow: var(--shadow-modal);
    background: var(--surface-elevated);
  }
  .search-row {
    display: flex;
    gap: 8px;
    align-items: center;
    padding: 8px 10px;
    border-bottom: 1px solid var(--border);
    flex-shrink: 0;
  }
  .search-icon {
    color: var(--fg-muted);
    display: inline-flex;
    padding-left: 2px;
  }
  .search-input {
    flex: 1;
    border: 0;
    background: transparent;
    color: var(--fg);
    font-family: inherit;
    font-size: 13px;
    outline: none;
    height: 28px;
  }
  .search-input::placeholder {
    color: var(--fg-subtle);
  }
  .mode-switch {
    display: inline-flex;
    padding: 2px;
    border-radius: var(--radius-md);
    background: var(--surface-2);
    border: 1px solid var(--border);
    flex-shrink: 0;
  }
  .mode-btn {
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    font-family: inherit;
    font-size: 11px;
    font-weight: 500;
    padding: 4px 8px;
    border-radius: 4px;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 5px;
  }
  .mode-btn.active {
    background: var(--surface-elevated);
    color: var(--fg);
    box-shadow: 0 1px 2px rgba(0, 0, 0, 0.2);
  }
  .cnt {
    font-family: var(--font-mono);
    font-size: 10px;
    opacity: 0.7;
    font-variant-numeric: tabular-nums;
  }
  .type-bar {
    display: flex;
    align-items: center;
    gap: 4px;
    padding: 6px 10px;
    border-bottom: 1px solid var(--border);
    overflow-x: auto;
    flex-shrink: 0;
    background: var(--surface-1);
  }
  .filter-chip {
    border: 1px solid var(--border);
    background: transparent;
    color: var(--fg-muted);
    font-family: var(--font-mono);
    font-size: 10.5px;
    padding: 2px 7px;
    border-radius: 999px;
    cursor: pointer;
    white-space: nowrap;
    display: inline-flex;
    align-items: center;
    gap: 4px;
  }
  .filter-chip:hover {
    background: var(--surface-2);
    color: var(--fg);
  }
  .filter-chip.active {
    background: var(--accent-soft);
    border-color: var(--accent-border);
    color: var(--accent-fg);
  }

  .body-split {
    flex: 1;
    display: grid;
    grid-template-columns: minmax(300px, 420px) 1fr;
    min-height: 0;
  }
  .results {
    overflow: auto;
    padding: 4px;
    border-right: 1px solid var(--border);
    position: relative;
    min-height: 0;
  }
  .vlist-spacer {
    position: relative;
    width: 100%;
  }
  .vrow-obj {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 38px;
  }
  .vrow-hit {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 52px;
  }
  .row {
    width: 100%;
    text-align: left;
    border: 0;
    background: transparent;
    color: var(--fg);
    padding: 5px 8px;
    border-radius: var(--radius-md);
    display: flex;
    align-items: center;
    gap: 8px;
    cursor: pointer;
    font-family: inherit;
  }
  .row.selected {
    background: var(--accent-soft);
  }
  .row-text {
    display: flex;
    flex-direction: column;
    min-width: 0;
    flex: 1;
    gap: 1px;
  }
  .row-name {
    font-family: var(--font-mono);
    font-size: 12px;
    font-weight: 600;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .row-path {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-subtle);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .content-row {
    flex-direction: column;
    align-items: flex-start;
    gap: 3px;
  }
  mark {
    background: rgba(250, 204, 21, 0.3);
    color: var(--fg);
    border-radius: 2px;
    padding: 0 1px;
  }
  .hit-top {
    display: flex;
    gap: 6px;
    align-items: center;
    width: 100%;
    min-width: 0;
  }
  .ln {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--accent-fg);
    flex-shrink: 0;
  }
  .hit-line {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-muted);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    max-width: 100%;
  }

  /* Preview Pane */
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
    padding: 0 10px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
    flex-shrink: 0;
  }
  .preview-title {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .preview-muted {
    font-size: 11.5px;
    color: var(--fg-subtle);
  }
  .preview-actions {
    display: flex;
    align-items: center;
    gap: 5px;
    flex-shrink: 0;
  }
  .preview-body {
    flex: 1;
    overflow: auto;
    min-height: 0;
    font-family: var(--font-mono);
    font-size: 11.5px;
    line-height: 18px;
    font-variant-numeric: tabular-nums;
  }
  .sql-lines {
    padding: 6px 0;
    width: max-content;
    min-width: 100%;
  }
  .sql-line {
    display: flex;
    padding: 0 10px 0 0;
  }
  .sql-line.hit-line-hl {
    background: var(--warn-soft);
  }
  .sql-ln {
    width: 38px;
    min-width: 38px;
    text-align: right;
    padding-right: 8px;
    color: var(--fg-subtle);
    user-select: none;
    flex-shrink: 0;
  }
  .sql-code {
    white-space: pre;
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
  .hint-row {
    display: flex;
    gap: 14px;
    padding: 6px 12px;
    border-top: 1px solid var(--border);
    background: var(--surface-1);
    font-size: 11px;
    color: var(--fg-muted);
    flex-shrink: 0;
  }
</style>
