<script lang="ts">
  import { invoke, type ContentHit, type FuzzyMatch } from "./api";

  interface Props {
    open: boolean;
    workspaceId: string;
    onClose: () => void;
    onSelectPath: (path: string) => void;
  }

  let { open, workspaceId, onClose, onSelectPath }: Props = $props();

  let mode = $state<"objects" | "content">("objects");
  let query = $state("");
  let matches = $state<FuzzyMatch[]>([]);
  let totalSize = $state(0);
  let hits = $state<ContentHit[]>([]);
  let truncated = $state(false);
  let activeIndex = $state(0);
  let loading = $state(false);
  let inputEl = $state<HTMLInputElement | null>(null);
  let resultsEl = $state<HTMLDivElement | null>(null);
  let scrollTop = $state(0);
  let viewportH = $state(360);
  let debounceTimer: ReturnType<typeof setTimeout> | undefined;

  const OBJ_ROW_H = 34;
  const HIT_ROW_H = 54;
  const OVERSCAN = 8;

  const rowH = $derived(mode === "objects" ? OBJ_ROW_H : HIT_ROW_H);
  const totalRows = $derived(mode === "objects" ? matches.length : hits.length);
  const vStart = $derived(Math.max(0, Math.floor(scrollTop / rowH) - OVERSCAN));
  const vEnd = $derived(Math.min(totalRows, Math.ceil((scrollTop + viewportH) / rowH) + OVERSCAN));
  const visibleMatches = $derived(
    matches.slice(vStart, vEnd).map((m, i) => ({ m, idx: vStart + i, top: (vStart + i) * OBJ_ROW_H })),
  );
  const visibleHits = $derived(
    hits.slice(vStart, vEnd).map((h, i) => ({ h, idx: vStart + i, top: (vStart + i) * HIT_ROW_H })),
  );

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
      activeIndex = 0;
      setTimeout(() => inputEl?.focus(), 10);
      runSearch("", "objects");
    }
  });

  function scheduleSearch(nextQuery: string, nextMode: "objects" | "content") {
    clearTimeout(debounceTimer);
    if (nextMode === "objects") {
      runSearch(nextQuery, nextMode);
    } else {
      debounceTimer = setTimeout(() => runSearch(nextQuery, nextMode), 180);
    }
  }

  async function runSearch(q: string, m: "objects" | "content") {
    if (!workspaceId) return;
    loading = true;
    try {
      if (m === "objects") {
        const res = await invoke<{ matches: FuzzyMatch[]; totalSize: number }>(
          "dbsync/fuzzy/search",
          { workspaceId, query: q, limit: 500 },
        );
        matches = res.matches || [];
        totalSize = res.totalSize || 0;
        activeIndex = 0;
        if (resultsEl) resultsEl.scrollTop = 0;
      } else {
        if (!q.trim()) {
          hits = [];
          truncated = false;
          return;
        }
        const res = await invoke<{ hits: ContentHit[]; truncated: boolean }>(
          "dbsync/fuzzy/content",
          { workspaceId, query: q, maxHits: 300 },
        );
        hits = res.hits || [];
        truncated = Boolean(res.truncated);
        activeIndex = 0;
        if (resultsEl) resultsEl.scrollTop = 0;
      }
    } finally {
      loading = false;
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
    if (mode === "objects") {
      const chosen = matches[activeIndex];
      if (chosen) {
        onSelectPath(chosen.item.path);
        onClose();
      }
    } else {
      const chosen = hits[activeIndex];
      if (chosen) {
        onSelectPath(chosen.path);
        onClose();
      }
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
      scheduleSearch(query, mode);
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
    <div class="palette dbx-card" role="dialog" aria-modal="true" aria-label="Fuzzy Finder">
      <div class="search-row">
        <input
          bind:this={inputEl}
          class="dbx-input search-input"
          type="text"
          placeholder={mode === "objects"
            ? "Fuzzy find object/file (e.g. hr pro emp)…"
            : "Search inside SQL files (e.g. billing_invoices)…"}
          bind:value={query}
          oninput={() => scheduleSearch(query, mode)}
          onkeydown={handleKeydown}
        />
        <div class="mode-tabs">
          <button
            type="button"
            class={["dbx-btn", "dbx-btn--ghost", mode === "objects" && "active-tab"]}
            onclick={() => {
              mode = "objects";
              scheduleSearch(query, "objects");
              inputEl?.focus();
            }}
          >
            Objects ({totalSize})
          </button>
          <button
            type="button"
            class={["dbx-btn", "dbx-btn--ghost", mode === "content" && "active-tab"]}
            onclick={() => {
              mode = "content";
              scheduleSearch(query, "content");
              inputEl?.focus();
            }}
          >
            SQL Text
          </button>
        </div>
      </div>

      <div
        class="results"
        bind:this={resultsEl}
        bind:clientHeight={viewportH}
        onscroll={(e) => (scrollTop = e.currentTarget.scrollTop)}
      >
        {#if loading && mode === "content"}
          <div class="empty">Searching SQL files…</div>
        {:else if mode === "objects"}
          {#if matches.length === 0}
            <div class="empty">No matching objects. Run Sync Now to populate the index.</div>
          {:else}
            <div class="vlist-spacer" style="height:{matches.length * OBJ_ROW_H}px">
              {#each visibleMatches as { m, idx, top } (m.item.key)}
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
                  <span class="type-pill">{m.item.type}</span>
                  <span class="path">
                    {#each segmentsFor(m.item.path, m.positions) as seg}
                      {#if seg.hit}<mark>{seg.text}</mark>{:else}{seg.text}{/if}
                    {/each}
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
            {#each visibleHits as { h, idx, top } (`${h.path}:${h.lineNumber}`)}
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
                  <span class="path">{h.path}</span>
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

      <footer class="hint-row">
        <span><kbd>↑↓</kbd> navigate</span>
        <span><kbd>Enter</kbd> open</span>
        <span><kbd>Tab</kbd> switch Objects / SQL Text</span>
        <span><kbd>Esc</kbd> close</span>
      </footer>
    </div>
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.45);
    display: flex;
    justify-content: center;
    align-items: flex-start;
    padding-top: 8vh;
    z-index: 80;
  }
  .palette {
    width: min(720px, 94vw);
    max-height: 76vh;
    display: flex;
    flex-direction: column;
    padding: 0;
    overflow: hidden;
    border-radius: 10px;
    box-shadow: 0 22px 60px rgba(0, 0, 0, 0.45);
    background: var(--color-background, #18181b);
  }
  .search-row {
    display: flex;
    gap: 8px;
    align-items: center;
    padding: 10px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 12%, transparent);
  }
  .search-input {
    flex: 1;
    font-size: 13px;
  }
  .mode-tabs {
    display: flex;
    gap: 4px;
    flex-shrink: 0;
  }
  .active-tab {
    background: color-mix(in srgb, #3b82f6 22%, transparent);
    color: #60a5fa;
  }
  .results {
    flex: 1;
    overflow: auto;
    padding: 0 4px;
    min-height: 120px;
    position: relative;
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
    height: 34px;
  }
  .vrow-hit {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 54px;
  }
  .row {
    width: 100%;
    text-align: left;
    border: 0;
    background: transparent;
    color: inherit;
    padding: 7px 10px;
    border-radius: 6px;
    display: flex;
    align-items: center;
    gap: 8px;
    cursor: pointer;
    font-size: 12px;
  }
  .content-row {
    flex-direction: column;
    align-items: flex-start;
    gap: 2px;
  }
  .row.selected {
    background: color-mix(in srgb, #3b82f6 20%, transparent);
  }
  .type-pill {
    font-size: 10px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    padding: 2px 6px;
    border-radius: 4px;
    background: color-mix(in srgb, currentColor 10%, transparent);
    flex-shrink: 0;
    min-width: 78px;
    text-align: center;
  }
  .path {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  mark {
    background: rgba(250, 204, 21, 0.35);
    color: inherit;
    border-radius: 2px;
    padding: 0 1px;
  }
  .hit-top {
    display: flex;
    gap: 4px;
    align-items: center;
  }
  .ln {
    font-family: ui-monospace, monospace;
    opacity: 0.6;
  }
  .hit-line {
    font-family: ui-monospace, monospace;
    font-size: 11px;
    opacity: 0.72;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    max-width: 100%;
  }
  .empty {
    padding: 24px 16px;
    text-align: center;
    font-size: 12px;
    opacity: 0.65;
  }
  .hint-row {
    display: flex;
    gap: 14px;
    padding: 7px 12px;
    border-top: 1px solid color-mix(in srgb, currentColor 10%, transparent);
    font-size: 11px;
    opacity: 0.65;
  }
  kbd {
    font-family: ui-monospace, monospace;
    font-size: 10px;
    padding: 1px 4px;
    border-radius: 3px;
    border: 1px solid color-mix(in srgb, currentColor 25%, transparent);
  }
</style>
