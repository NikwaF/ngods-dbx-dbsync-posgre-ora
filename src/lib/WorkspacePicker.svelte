<script lang="ts">
  import Icon from "./Icon.svelte";
  import type { WorkspaceMapping } from "./api";

  interface Props {
    workspaces: WorkspaceMapping[];
    activeId: string;
    open: boolean;
    onOpenChange: (next: boolean) => void;
    onSelect: (id: string) => void;
  }

  let { workspaces, activeId, open, onOpenChange, onSelect }: Props = $props();

  let query = $state("");
  let activeIndex = $state(0);
  let rootEl = $state<HTMLDivElement | null>(null);
  let triggerEl = $state<HTMLButtonElement | null>(null);
  let inputEl = $state<HTMLInputElement | null>(null);
  let listEl = $state<HTMLDivElement | null>(null);

  const activeWorkspace = $derived(
    workspaces.find((w) => w.id === activeId) || workspaces[0] || null,
  );

  interface ScoredWorkspace {
    ws: WorkspaceMapping;
    score: number;
    namePositions: number[];
    pathPositions: number[];
    metaMatched: boolean;
  }

  function isBoundary(ch: string): boolean {
    return ch === "/" || ch === "\\" || ch === "_" || ch === "-" || ch === "." || ch === " ";
  }

  function scoreSingle(text: string, pattern: string): { score: number; positions: number[] } | null {
    if (!pattern) return { score: 0, positions: [] };
    const subIdx = text.indexOf(pattern);
    if (subIdx >= 0) {
      const positions = Array.from({ length: pattern.length }, (_, i) => subIdx + i);
      let bonus = 40 + pattern.length * 10;
      if (subIdx === 0 || isBoundary(text[subIdx - 1])) bonus += 20;
      return { score: bonus, positions };
    }
    const positions: number[] = [];
    let score = 0;
    let prev = -1;
    let pi = 0;
    for (let ti = 0; ti < text.length && pi < pattern.length; ti++) {
      if (text[ti] !== pattern[pi]) continue;
      positions.push(ti);
      score += 10;
      if (prev >= 0 && ti === prev + 1) score += 15;
      if (ti === 0 || isBoundary(text[ti - 1])) score += 12;
      prev = ti;
      pi++;
    }
    if (pi !== pattern.length) return null;
    return { score, positions };
  }

  const filtered = $derived.by<ScoredWorkspace[]>(() => {
    const tokens = query.trim().toLowerCase().split(/\s+/).filter(Boolean);
    if (tokens.length === 0) {
      return workspaces.map((ws) => ({
        ws,
        score: ws.id === activeId ? 1 : 0,
        namePositions: [],
        pathPositions: [],
        metaMatched: false,
      }));
    }

    const out: ScoredWorkspace[] = [];
    for (const ws of workspaces) {
      const nameLower = ws.name.toLowerCase();
      const metaLower = `${ws.dialect} ${ws.environment} ${ws.defaultDatabase || ""}`.toLowerCase();
      const pathLower = ws.repoPath.toLowerCase();

      let total = 0;
      let matched = true;
      let metaMatched = false;
      const namePos = new Set<number>();
      const pathPos = new Set<number>();

      for (const tok of tokens) {
        const mName = scoreSingle(nameLower, tok);
        const mMeta = scoreSingle(metaLower, tok);
        const mPath = scoreSingle(pathLower, tok);

        let bestKind: "name" | "meta" | "path" | null = null;
        let bestScore = -1;
        let bestPos: number[] = [];

        if (mName && mName.score + 20 > bestScore) {
          bestKind = "name";
          bestScore = mName.score + 20;
          bestPos = mName.positions;
        }
        if (mMeta && mMeta.score + 5 > bestScore) {
          bestKind = "meta";
          bestScore = mMeta.score + 5;
          bestPos = [];
        }
        if (mPath && mPath.score > bestScore) {
          bestKind = "path";
          bestScore = mPath.score;
          bestPos = mPath.positions;
        }

        if (!bestKind) {
          matched = false;
          break;
        }
        total += bestScore;
        if (bestKind === "name") {
          for (const p of bestPos) namePos.add(p);
        } else if (bestKind === "path") {
          for (const p of bestPos) pathPos.add(p);
        } else {
          metaMatched = true;
        }
      }

      if (!matched) continue;
      total -= Math.floor(nameLower.length / 10);
      out.push({
        ws,
        score: total,
        namePositions: Array.from(namePos).sort((a, b) => a - b),
        pathPositions: Array.from(pathPos).sort((a, b) => a - b),
        metaMatched,
      });
    }

    out.sort((a, b) => {
      if (a.score !== b.score) return b.score - a.score;
      return a.ws.name.localeCompare(b.ws.name);
    });
    return out;
  });

  function segmentsFor(text: string, positions: number[]): Array<{ text: string; hit: boolean }> {
    if (!positions || positions.length === 0) return [{ text, hit: false }];
    const posSet = new Set(positions);
    const out: Array<{ text: string; hit: boolean }> = [];
    for (let i = 0; i < text.length; i++) {
      const hit = posSet.has(i);
      const last = out[out.length - 1];
      if (last && last.hit === hit) last.text += text[i];
      else out.push({ text: text[i], hit });
    }
    return out;
  }

  function dialectShort(dialect: string): string {
    return dialect === "oracle" ? "ORA" : "PG";
  }

  function envTone(env: string): string {
    const e = (env || "").toLowerCase();
    if (e === "prod" || e === "production") return "prod";
    if (e === "staging" || e === "stg") return "staging";
    return "dev";
  }

  function closePopover(refocusTrigger = false) {
    onOpenChange(false);
    if (refocusTrigger) queueMicrotask(() => triggerEl?.focus());
  }

  function choose(ws: WorkspaceMapping) {
    closePopover(true);
    if (ws.id !== activeId) {
      onSelect(ws.id);
    }
  }

  function scrollActiveIntoView() {
    queueMicrotask(() => {
      const el = listEl?.querySelector<HTMLElement>(`[data-idx="${activeIndex}"]`);
      el?.scrollIntoView({ block: "nearest" });
    });
  }

  function handleInputKeydown(e: KeyboardEvent) {
    if (e.key === "ArrowDown" || (e.ctrlKey && e.key.toLowerCase() === "n")) {
      if (filtered.length === 0) return;
      e.preventDefault();
      activeIndex = (activeIndex + 1) % filtered.length;
      scrollActiveIntoView();
    } else if (e.key === "ArrowUp" || (e.ctrlKey && e.key.toLowerCase() === "p")) {
      if (filtered.length === 0) return;
      e.preventDefault();
      activeIndex = (activeIndex - 1 + filtered.length) % filtered.length;
      scrollActiveIntoView();
    } else if (e.key === "Enter") {
      e.preventDefault();
      const target = filtered[activeIndex];
      if (target) choose(target.ws);
    } else if (e.key === "Escape") {
      e.preventDefault();
      e.stopPropagation();
      closePopover(true);
    }
  }

  $effect(() => {
    if (!open) return;
    query = "";
    const curIdx = workspaces.findIndex((w) => w.id === activeId);
    activeIndex = curIdx >= 0 ? curIdx : 0;
    queueMicrotask(() => {
      inputEl?.focus();
      scrollActiveIntoView();
    });

    function onDocPointerDown(e: MouseEvent) {
      if (rootEl && !rootEl.contains(e.target as Node)) {
        closePopover(false);
      }
    }
    window.addEventListener("mousedown", onDocPointerDown);
    return () => window.removeEventListener("mousedown", onDocPointerDown);
  });

  $effect(() => {
    if (activeIndex >= filtered.length) {
      activeIndex = Math.max(0, filtered.length - 1);
    }
  });
</script>

<div class="ws-picker-wrap" bind:this={rootEl}>
  <button
    bind:this={triggerEl}
    type="button"
    class={["ws-trigger", open && "open"]}
    aria-haspopup="listbox"
    aria-expanded={open}
    title={activeWorkspace
      ? `${activeWorkspace.name} · ${activeWorkspace.dialect} (${activeWorkspace.environment}) — Ctrl+Shift+O\n${activeWorkspace.repoPath}`
      : "Select workspace (Ctrl+Shift+O)"}
    onclick={() => onOpenChange(!open)}
  >
    <Icon name="database" size={13} class="ws-icon" />
    <span class="ws-trigger-name">{activeWorkspace?.name || "Select workspace"}</span>
    {#if activeWorkspace}
      <span class={["env-dot-pill", envTone(activeWorkspace.environment)]}>
        {dialectShort(activeWorkspace.dialect)} · {activeWorkspace.environment}
      </span>
    {/if}
    <Icon name="chevron-down" size={11} class="ws-chev" />
  </button>

  {#if open}
    <div class="ws-popover" role="dialog" aria-label="Switch workspace">
      <div class="ws-search-row">
        <Icon name="search" size={13} class="ws-search-icon" />
        <input
          bind:this={inputEl}
          class="ws-search-input"
          type="text"
          placeholder="Fuzzy find workspace… (e.g. pg oti prod)"
          bind:value={query}
          oninput={() => (activeIndex = 0)}
          onkeydown={handleInputKeydown}
        />
        {#if query}
          <button
            type="button"
            class="ws-clear"
            title="Clear"
            onclick={() => {
              query = "";
              activeIndex = 0;
              inputEl?.focus();
            }}
          >
            <Icon name="x" size={11} />
          </button>
        {/if}
      </div>

      <div class="ws-list" role="listbox" bind:this={listEl}>
        {#if filtered.length === 0}
          <div class="ws-empty">No workspaces match "{query}"</div>
        {:else}
          {#each filtered as entry, idx (entry.ws.id)}
            <button
              type="button"
              role="option"
              aria-selected={entry.ws.id === activeId}
              data-idx={idx}
              class={[
                "ws-item",
                idx === activeIndex && "focused",
                entry.ws.id === activeId && "current",
              ]}
              onmouseenter={() => (activeIndex = idx)}
              onclick={() => choose(entry.ws)}
            >
              <span class="ws-check">
                {#if entry.ws.id === activeId}
                  <Icon name="check" size={12} />
                {/if}
              </span>
              <div class="ws-item-body">
                <div class="ws-item-top">
                  <span class="ws-item-name">
                    {#each segmentsFor(entry.ws.name, entry.namePositions) as seg}
                      {#if seg.hit}<mark>{seg.text}</mark>{:else}{seg.text}{/if}
                    {/each}
                  </span>
                  <span class="ws-badges">
                    <span class={["d-pill", entry.ws.dialect === "oracle" ? "ora" : "pg"]}>
                      {dialectShort(entry.ws.dialect)}
                    </span>
                    <span class={["e-pill", envTone(entry.ws.environment), entry.metaMatched && "hit"]}>
                      {entry.ws.environment}
                    </span>
                  </span>
                </div>
                <div class="ws-item-path">
                  {#each segmentsFor(entry.ws.repoPath, entry.pathPositions) as seg}
                    {#if seg.hit}<mark>{seg.text}</mark>{:else}{seg.text}{/if}
                  {/each}
                </div>
              </div>
            </button>
          {/each}
        {/if}
      </div>

      <div class="ws-footer">
        <span class="ws-count">{filtered.length} / {workspaces.length}</span>
        <span class="ws-hints">
          <span><kbd class="kbd">↑↓</kbd> move</span>
          <span><kbd class="kbd">↵</kbd> switch</span>
          <span><kbd class="kbd">Esc</kbd></span>
        </span>
      </div>
    </div>
  {/if}
</div>

<style>
  .ws-picker-wrap {
    position: relative;
    display: flex;
    align-items: center;
    min-width: 0;
  }
  .ws-trigger {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    height: 26px;
    padding: 0 7px 0 8px;
    max-width: 300px;
    border-radius: var(--radius-md);
    border: 1px solid var(--border);
    background: var(--surface-1);
    color: var(--fg);
    font-family: inherit;
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    outline: none;
    transition: background 90ms ease, border-color 90ms ease, box-shadow 100ms ease;
  }
  .ws-trigger:hover {
    background: var(--surface-2);
    border-color: var(--border-strong);
  }
  .ws-trigger:focus-visible,
  .ws-trigger.open {
    border-color: var(--accent);
    box-shadow: 0 0 0 2px var(--accent-soft);
  }
  .ws-trigger :global(.ws-icon) {
    color: var(--fg-muted);
    flex-shrink: 0;
  }
  .ws-trigger :global(.ws-chev) {
    color: var(--fg-muted);
    flex-shrink: 0;
  }
  .ws-trigger-name {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    min-width: 0;
  }
  .env-dot-pill {
    font-family: var(--font-mono);
    font-size: 10px;
    font-weight: 600;
    line-height: 1;
    padding: 2px 5px;
    border-radius: 4px;
    flex-shrink: 0;
    background: var(--surface-2);
    color: var(--fg-muted);
  }
  .env-dot-pill.prod {
    background: var(--danger-soft);
    color: var(--danger);
  }
  .env-dot-pill.staging {
    background: var(--warn-soft);
    color: var(--warn);
  }
  .env-dot-pill.dev {
    background: var(--accent-soft);
    color: var(--accent-fg);
  }

  .ws-popover {
    position: absolute;
    top: calc(100% + 5px);
    left: 0;
    width: min(380px, calc(100vw - 24px));
    z-index: 70;
    border-radius: var(--radius-lg);
    background: var(--surface-elevated);
    box-shadow: var(--shadow-popover);
    overflow: hidden;
    display: flex;
    flex-direction: column;
  }
  .ws-search-row {
    display: flex;
    align-items: center;
    gap: 7px;
    padding: 7px 10px;
    border-bottom: 1px solid var(--border);
    background: var(--surface-1);
  }
  .ws-search-row :global(.ws-search-icon) {
    color: var(--fg-muted);
    flex-shrink: 0;
  }
  .ws-search-input {
    flex: 1;
    min-width: 0;
    border: 0;
    background: transparent;
    color: var(--fg);
    font-family: inherit;
    font-size: 12px;
    outline: none;
  }
  .ws-search-input::placeholder {
    color: var(--fg-subtle);
  }
  .ws-clear {
    border: 0;
    background: transparent;
    color: var(--fg-muted);
    padding: 2px;
    border-radius: var(--radius-sm);
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }
  .ws-clear:hover {
    background: var(--surface-2);
    color: var(--fg);
  }

  .ws-list {
    max-height: 290px;
    overflow: auto;
    padding: 4px;
    display: flex;
    flex-direction: column;
    gap: 1px;
  }
  .ws-item {
    width: 100%;
    border: 0;
    background: transparent;
    color: var(--fg);
    text-align: left;
    padding: 6px 8px;
    border-radius: var(--radius-md);
    cursor: pointer;
    font-family: inherit;
    display: flex;
    align-items: flex-start;
    gap: 6px;
  }
  .ws-item.focused {
    background: var(--accent-soft);
  }
  .ws-item.current:not(.focused) {
    background: var(--surface-2);
  }
  .ws-check {
    width: 14px;
    height: 16px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--accent-fg);
    flex-shrink: 0;
    margin-top: 1px;
  }
  .ws-item-body {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .ws-item-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    min-width: 0;
  }
  .ws-item-name {
    font-family: var(--font-mono);
    font-size: 12px;
    font-weight: 600;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    min-width: 0;
  }
  .ws-badges {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
  }
  .d-pill,
  .e-pill {
    font-family: var(--font-mono);
    font-size: 9.5px;
    font-weight: 600;
    line-height: 1.3;
    padding: 1px 4px;
    border-radius: 3px;
  }
  .d-pill.pg {
    background: color-mix(in srgb, #3b82f6 14%, transparent);
    color: var(--accent-fg);
  }
  .d-pill.ora {
    background: color-mix(in srgb, #f59e0b 14%, transparent);
    color: var(--warn);
  }
  .e-pill.prod {
    background: var(--danger-soft);
    color: var(--danger);
  }
  .e-pill.staging {
    background: var(--warn-soft);
    color: var(--warn);
  }
  .e-pill.dev {
    background: var(--surface-2);
    color: var(--fg-muted);
  }
  .e-pill.hit {
    outline: 1px solid rgba(250, 204, 21, 0.7);
  }
  .ws-item-path {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-subtle);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  mark {
    background: rgba(250, 204, 21, 0.3);
    color: var(--fg);
    border-radius: 2px;
    padding: 0 1px;
  }
  .ws-empty {
    padding: 20px 12px;
    text-align: center;
    color: var(--fg-muted);
    font-size: 12px;
  }
  .ws-footer {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 5px 10px;
    border-top: 1px solid var(--border);
    background: var(--surface-1);
    font-size: 10.5px;
    color: var(--fg-muted);
  }
  .ws-count {
    font-family: var(--font-mono);
    font-variant-numeric: tabular-nums;
  }
  .ws-hints {
    display: inline-flex;
    align-items: center;
    gap: 9px;
  }
  .ws-hints span {
    display: inline-flex;
    align-items: center;
    gap: 3px;
  }
</style>
