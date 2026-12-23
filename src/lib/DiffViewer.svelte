<script lang="ts">
  import Icon from "./Icon.svelte";
  import { parseObjectPath } from "./pathUtils";
  import { tokenizeSqlLine } from "./sqlHighlight";

  interface Props {
    path: string;
    mode: "diff" | "file";
    content: string;
    loading: boolean;
    staged?: boolean;
    canStageAction?: boolean;
    onStageToggle?: () => void;
    onDiscard?: () => void;
    onCopy?: (text: string) => void;
  }

  let {
    path,
    mode,
    content,
    loading,
    staged = false,
    canStageAction = false,
    onStageToggle,
    onDiscard,
    onCopy,
  }: Props = $props();

  let layout = $state<"unified" | "split">("unified");
  let wrapLines = $state(false);
  let copied = $state(false);
  let scrollEl = $state<HTMLDivElement | null>(null);
  let scrollTop = $state(0);
  let viewportH = $state(500);
  let currentHunk = $state(0);

  const ROW_H = 20;
  const OVERSCAN = 24;

  interface UnifiedRow {
    idx: number;
    oldNum: number | null;
    newNum: number | null;
    kind: "add" | "del" | "hunk" | "meta" | "ctx";
    prefix: string;
    code: string;
  }

  interface SplitCell {
    num: number | null;
    kind: "add" | "del" | "ctx" | "empty";
    code: string;
  }

  type SplitRow =
    | { idx: number; isHeader: true; kind: "hunk" | "meta"; text: string }
    | { idx: number; isHeader: false; left: SplitCell; right: SplitCell };

  const parsedPath = $derived(path ? parseObjectPath(path) : null);

  const parsed = $derived.by(() => {
    if (!content) {
      return { unified: [] as UnifiedRow[], added: 0, deleted: 0, hunkRows: [] as number[] };
    }
    const raw = content.replace(/\r\n/g, "\n").split("\n");
    if (raw.length > 0 && raw[raw.length - 1] === "") raw.pop();

    const unified: UnifiedRow[] = [];
    const hunkRows: number[] = [];
    let added = 0;
    let deleted = 0;
    let oldLn = 0;
    let newLn = 0;

    for (let i = 0; i < raw.length; i++) {
      const text = raw[i];
      if (mode === "file") {
        unified.push({
          idx: i,
          oldNum: null,
          newNum: i + 1,
          kind: "ctx",
          prefix: "",
          code: text,
        });
        continue;
      }

      if (text.startsWith("@@")) {
        const m = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(text);
        if (m) {
          oldLn = Number(m[1]);
          newLn = Number(m[2]);
        }
        hunkRows.push(unified.length);
        unified.push({ idx: unified.length, oldNum: null, newNum: null, kind: "hunk", prefix: "", code: text });
      } else if (
        text.startsWith("diff --git") ||
        text.startsWith("index ") ||
        text.startsWith("new file mode") ||
        text.startsWith("deleted file mode") ||
        text.startsWith("--- ") ||
        text.startsWith("+++ ") ||
        text.startsWith("\\ No newline")
      ) {
        // Hide noisy git plumbing headers so user sees clean SQL immediately
        if (text.startsWith("--- ") || text.startsWith("+++ ")) continue;
        if (text.startsWith("diff --git") || text.startsWith("index ") || text.startsWith("new file mode") || text.startsWith("deleted file mode")) continue;
        unified.push({ idx: unified.length, oldNum: null, newNum: null, kind: "meta", prefix: "", code: text });
      } else if (text.startsWith("+")) {
        added++;
        unified.push({
          idx: unified.length,
          oldNum: null,
          newNum: newLn > 0 ? newLn++ : null,
          kind: "add",
          prefix: "+",
          code: text.slice(1),
        });
      } else if (text.startsWith("-")) {
        deleted++;
        unified.push({
          idx: unified.length,
          oldNum: oldLn > 0 ? oldLn++ : null,
          newNum: null,
          kind: "del",
          prefix: "-",
          code: text.slice(1),
        });
      } else {
        const code = text.startsWith(" ") ? text.slice(1) : text;
        unified.push({
          idx: unified.length,
          oldNum: oldLn > 0 ? oldLn++ : null,
          newNum: newLn > 0 ? newLn++ : null,
          kind: "ctx",
          prefix: " ",
          code,
        });
      }
    }
    return { unified, added, deleted, hunkRows };
  });

  const splitParsed = $derived.by(() => {
    if (mode !== "diff" || layout !== "split") {
      return { rows: [] as SplitRow[], hunkRows: [] as number[] };
    }
    const rows: SplitRow[] = [];
    const hunkRows: number[] = [];
    const src = parsed.unified;
    let i = 0;
    while (i < src.length) {
      const r = src[i];
      if (r.kind === "hunk" || r.kind === "meta") {
        if (r.kind === "hunk") hunkRows.push(rows.length);
        rows.push({ idx: rows.length, isHeader: true, kind: r.kind, text: r.code });
        i++;
      } else if (r.kind === "ctx") {
        rows.push({
          idx: rows.length,
          isHeader: false,
          left: { num: r.oldNum, kind: "ctx", code: r.code },
          right: { num: r.newNum, kind: "ctx", code: r.code },
        });
        i++;
      } else {
        const dels: UnifiedRow[] = [];
        const adds: UnifiedRow[] = [];
        while (i < src.length && (src[i].kind === "del" || src[i].kind === "add")) {
          if (src[i].kind === "del") dels.push(src[i]);
          else adds.push(src[i]);
          i++;
        }
        const n = Math.max(dels.length, adds.length);
        for (let k = 0; k < n; k++) {
          const d = dels[k];
          const a = adds[k];
          rows.push({
            idx: rows.length,
            isHeader: false,
            left: d ? { num: d.oldNum, kind: "del", code: d.code } : { num: null, kind: "empty", code: "" },
            right: a ? { num: a.newNum, kind: "add", code: a.code } : { num: null, kind: "empty", code: "" },
          });
        }
      }
    }
    return { rows, hunkRows };
  });

  const activeTotalRows = $derived(
    mode === "diff" && layout === "split" ? splitParsed.rows.length : parsed.unified.length,
  );
  const activeHunks = $derived(
    mode === "diff" && layout === "split" ? splitParsed.hunkRows : parsed.hunkRows,
  );

  // Reset scroll when switching file/mode
  $effect(() => {
    void path;
    void mode;
    void staged;
    scrollTop = 0;
    currentHunk = 0;
    if (scrollEl) scrollEl.scrollTop = 0;
  });

  const useVirtual = $derived(!wrapLines || activeTotalRows > 600);
  const vStart = $derived(useVirtual ? Math.max(0, Math.floor(scrollTop / ROW_H) - OVERSCAN) : 0);
  const vEnd = $derived(
    useVirtual
      ? Math.min(activeTotalRows, Math.ceil((scrollTop + viewportH) / ROW_H) + OVERSCAN)
      : activeTotalRows,
  );

  const visibleUnified = $derived(
    mode === "diff" && layout === "split"
      ? []
      : parsed.unified.slice(vStart, vEnd).map((r, i) => ({
          r,
          top: (vStart + i) * ROW_H,
          tokens: r.kind === "hunk" || r.kind === "meta" ? null : tokenizeSqlLine(r.code),
        })),
  );

  const visibleSplit = $derived(
    mode === "diff" && layout === "split"
      ? splitParsed.rows.slice(vStart, vEnd).map((row, i) => ({
          row,
          top: (vStart + i) * ROW_H,
          leftTokens: row.isHeader || row.left.kind === "empty" ? null : tokenizeSqlLine(row.left.code),
          rightTokens: row.isHeader || row.right.kind === "empty" ? null : tokenizeSqlLine(row.right.code),
        }))
      : [],
  );

  function jumpHunk(delta: number) {
    if (!scrollEl || activeHunks.length === 0) return;
    currentHunk = (currentHunk + delta + activeHunks.length) % activeHunks.length;
    const targetRow = activeHunks[currentHunk];
    scrollEl.scrollTop = Math.max(0, targetRow * ROW_H - 40);
  }

  function extractCopyText(): string {
    if (mode === "file") return content;
    return parsed.unified
      .filter((r) => r.kind === "add" || r.kind === "ctx")
      .map((r) => r.code)
      .join("\n");
  }

  let copyTimer: ReturnType<typeof setTimeout> | undefined;
  async function handleCopy() {
    const text = extractCopyText();
    if (!text) return;
    if (onCopy) {
      onCopy(text);
    } else {
      try {
        const api = window.dbxPlugin as unknown as { copy?: (t: string) => Promise<void> };
        if (api?.copy) await api.copy(text);
        else await navigator.clipboard.writeText(text);
      } catch {
        return;
      }
    }
    copied = true;
    clearTimeout(copyTimer);
    copyTimer = setTimeout(() => (copied = false), 1500);
  }
</script>

<div class="viewer">
  <header class="viewer-header">
    {#if parsedPath}
      <div class="title-block">
        <span class={["type-chip", parsedPath.typeTone]}>{parsedPath.typeShort}</span>
        <span class="obj-name" title={path}>{parsedPath.name}</span>
        <span class="obj-dir" title={path}>{parsedPath.dir}</span>
        {#if mode === "diff"}
          <span class={["mode-pill", staged ? "staged" : "working"]}>
            {staged ? "Staged" : "Working"}
          </span>
          {#if parsed.added > 0 || parsed.deleted > 0}
            <span class="diff-stats">
              {#if parsed.added > 0}<span class="stat-add">+{parsed.added}</span>{/if}
              {#if parsed.deleted > 0}<span class="stat-del">−{parsed.deleted}</span>{/if}
            </span>
          {/if}
        {:else}
          <span class="mode-pill preview">SQL</span>
        {/if}
      </div>

      <div class="viewer-tools">
        {#if mode === "diff" && activeHunks.length > 0}
          <div class="tool-group">
            <button
              class="btn btn-ghost btn-icon btn-xs"
              type="button"
              title="Previous change hunk"
              onclick={() => jumpHunk(-1)}
            >
              <Icon name="arrow-up" size={13} />
            </button>
            <span class="hunk-count">{currentHunk + 1}/{activeHunks.length}</span>
            <button
              class="btn btn-ghost btn-icon btn-xs"
              type="button"
              title="Next change hunk"
              onclick={() => jumpHunk(1)}
            >
              <Icon name="arrow-down" size={13} />
            </button>
          </div>
        {/if}

        {#if mode === "diff"}
          <button
            class={["btn", "btn-ghost", "btn-xs", layout === "split" && "tool-active"]}
            type="button"
            title={layout === "split" ? "Switch to Unified diff" : "Switch to Side-by-Side diff"}
            onclick={() => (layout = layout === "unified" ? "split" : "unified")}
          >
            <Icon name="columns" size={13} />
            <span>{layout === "split" ? "Split" : "Unified"}</span>
          </button>
        {/if}

        <button
          class={["btn", "btn-ghost", "btn-icon", "btn-xs", wrapLines && "tool-active"]}
          type="button"
          title="Toggle word wrap"
          onclick={() => (wrapLines = !wrapLines)}
        >
          <Icon name="wrap" size={13} />
        </button>

        <button
          class="btn btn-ghost btn-xs"
          type="button"
          title={mode === "diff" ? "Copy resulting SQL" : "Copy SQL"}
          disabled={!content}
          onclick={handleCopy}
        >
          <Icon name={copied ? "check" : "copy"} size={13} />
          <span>{copied ? "Copied" : "Copy"}</span>
        </button>

        {#if mode === "diff" && canStageAction && onStageToggle}
          <span class="tool-sep"></span>
          {#if !staged && onDiscard}
            <button
              class="btn btn-ghost btn-xs discard-btn"
              type="button"
              title="Discard changes to this file"
              onclick={onDiscard}
            >
              <Icon name="undo" size={13} />
            </button>
          {/if}
          <button
            class={["btn", "btn-xs", staged ? "btn-ghost" : "btn-primary"]}
            type="button"
            onclick={onStageToggle}
          >
            <Icon name={staged ? "minus" : "plus"} size={12} />
            <span>{staged ? "Unstage" : "Stage"}</span>
          </button>
        {/if}
      </div>
    {:else}
      <span class="placeholder-title">Diff &amp; SQL Inspector</span>
      <div class="viewer-tools">
        <span class="hint-chip"><span class="kbd">↑↓</span> navigate</span>
        <span class="hint-chip"><span class="kbd">Space</span> stage</span>
        <span class="hint-chip"><span class="kbd">Ctrl+K</span> find object</span>
      </div>
    {/if}
  </header>

  <div
    class={["viewer-body", wrapLines && !useVirtual && "wrap-mode"]}
    bind:this={scrollEl}
    bind:clientHeight={viewportH}
    onscroll={(e) => (scrollTop = e.currentTarget.scrollTop)}
  >
    {#if loading}
      <div class="empty-state">
        <Icon name="refresh" size={16} class="spin" />
        <span>Loading {mode === "diff" ? "diff" : "SQL"}…</span>
      </div>
    {:else if !path}
      <div class="empty-state">
        <div class="empty-title">No file selected</div>
        <div class="empty-sub">
          Pick a changed object on the left with mouse or <span class="kbd">↑</span><span class="kbd">↓</span>, or press <span class="kbd">Ctrl+K</span> to search all synced objects.
        </div>
      </div>
    {:else if activeTotalRows === 0}
      <div class="empty-state">
        <div class="empty-title">No diff content</div>
        <div class="empty-sub">This file has no textual differences to display.</div>
      </div>
    {:else if mode === "diff" && layout === "split"}
      <div class="vcanvas" style={useVirtual ? `height:${splitParsed.rows.length * ROW_H}px` : ""}>
        {#each visibleSplit as { row, top, leftTokens, rightTokens } (row.idx)}
          {#if row.isHeader}
            <div
              class={["diff-row", "split-header", row.kind, useVirtual && "vrow"]}
              style={useVirtual ? `transform:translateY(${top}px)` : ""}
            >
              {row.text}
            </div>
          {:else}
            <div
              class={["diff-row", "split-row", useVirtual && "vrow"]}
              style={useVirtual ? `transform:translateY(${top}px)` : ""}
            >
              <div class={["split-cell", row.left.kind]}>
                <span class="gutter">{row.left.num ?? ""}</span>
                <span class="code">
                  {#if leftTokens}
                    {#each leftTokens as tok}{#if tok.kind === "plain"}{tok.text}{:else}<span class={`tok-${tok.kind}`}>{tok.text}</span>{/if}{/each}
                  {/if}
                </span>
              </div>
              <div class={["split-cell", row.right.kind]}>
                <span class="gutter">{row.right.num ?? ""}</span>
                <span class="code">
                  {#if rightTokens}
                    {#each rightTokens as tok}{#if tok.kind === "plain"}{tok.text}{:else}<span class={`tok-${tok.kind}`}>{tok.text}</span>{/if}{/each}
                  {/if}
                </span>
              </div>
            </div>
          {/if}
        {/each}
      </div>
    {:else}
      <div class="vcanvas" style={useVirtual ? `height:${parsed.unified.length * ROW_H}px` : ""}>
        {#each visibleUnified as { r, top, tokens } (r.idx)}
          <div
            class={["diff-row", "uni-row", r.kind, useVirtual && "vrow"]}
            style={useVirtual ? `transform:translateY(${top}px)` : ""}
          >
            {#if mode === "diff"}
              <span class="gutter">{r.oldNum ?? ""}</span>
              <span class="gutter">{r.newNum ?? ""}</span>
              <span class="sign">{r.prefix}</span>
            {:else}
              <span class="gutter single">{r.newNum ?? ""}</span>
            {/if}
            <span class="code">
              {#if tokens}
                {#each tokens as tok}{#if tok.kind === "plain"}{tok.text}{:else}<span class={`tok-${tok.kind}`}>{tok.text}</span>{/if}{/each}
              {:else}
                {r.code}
              {/if}
            </span>
          </div>
        {/each}
      </div>
    {/if}
  </div>
</div>

<style>
  .viewer {
    display: flex;
    flex-direction: column;
    height: 100%;
    min-height: 0;
    background: var(--bg);
  }
  .viewer-header {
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
  .title-block {
    display: flex;
    align-items: center;
    gap: 6px;
    min-width: 0;
    flex: 1;
  }
  .obj-name {
    font-family: var(--font-mono);
    font-size: 12px;
    font-weight: 600;
    color: var(--fg);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .obj-dir {
    font-family: var(--font-mono);
    font-size: 11px;
    color: var(--fg-subtle);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .mode-pill {
    font-size: 10px;
    font-weight: 600;
    padding: 1px 6px;
    border-radius: 999px;
    flex-shrink: 0;
  }
  .mode-pill.staged { background: var(--ok-soft); color: var(--ok); }
  .mode-pill.working { background: var(--warn-soft); color: var(--warn); }
  .mode-pill.preview { background: var(--accent-soft); color: var(--accent-fg); }

  .diff-stats {
    display: inline-flex;
    gap: 5px;
    font-family: var(--font-mono);
    font-size: 11px;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
    flex-shrink: 0;
  }
  .stat-add { color: var(--ok); }
  .stat-del { color: var(--danger); }

  .viewer-tools {
    display: flex;
    align-items: center;
    gap: 4px;
    flex-shrink: 0;
  }
  .tool-group {
    display: inline-flex;
    align-items: center;
    gap: 2px;
    padding-right: 4px;
  }
  .hunk-count {
    font-family: var(--font-mono);
    font-size: 10.5px;
    color: var(--fg-muted);
    font-variant-numeric: tabular-nums;
    min-width: 28px;
    text-align: center;
  }
  .tool-active {
    background: var(--accent-soft);
    color: var(--accent-fg);
  }
  .tool-sep {
    width: 1px;
    height: 16px;
    background: var(--border);
    margin: 0 3px;
  }
  .discard-btn:hover {
    color: var(--danger);
  }
  .placeholder-title {
    font-size: 12px;
    font-weight: 500;
    color: var(--fg-muted);
  }
  .hint-chip {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    font-size: 11px;
    color: var(--fg-subtle);
    margin-left: 8px;
  }

  .viewer-body {
    flex: 1;
    overflow: auto;
    min-height: 0;
    position: relative;
    font-family: var(--font-mono);
    font-size: 12px;
    line-height: 20px;
    font-variant-numeric: tabular-nums;
  }
  .vcanvas {
    position: relative;
    min-width: 100%;
    width: max-content;
  }
  .wrap-mode .vcanvas {
    width: 100%;
  }
  .vrow {
    position: absolute;
    left: 0;
    right: 0;
    top: 0;
    height: 20px;
  }
  .diff-row {
    display: flex;
    align-items: stretch;
    min-height: 20px;
  }
  .uni-row.add { background: var(--diff-add-bg); }
  .uni-row.del { background: var(--diff-del-bg); }
  .uni-row.hunk {
    background: var(--diff-hunk-bg);
    color: var(--diff-hunk-fg);
    font-size: 11px;
  }
  .uni-row.meta { color: var(--fg-subtle); }

  .gutter {
    width: 44px;
    min-width: 44px;
    padding: 0 7px 0 4px;
    text-align: right;
    color: var(--fg-subtle);
    user-select: none;
    flex-shrink: 0;
    border-right: 1px solid var(--border);
  }
  .gutter.single {
    width: 48px;
    min-width: 48px;
  }
  .uni-row.add .gutter { background: var(--diff-add-gutter); color: var(--diff-add-fg); }
  .uni-row.del .gutter { background: var(--diff-del-gutter); color: var(--diff-del-fg); }
  .sign {
    width: 18px;
    min-width: 18px;
    text-align: center;
    user-select: none;
    flex-shrink: 0;
    font-weight: 600;
  }
  .uni-row.add .sign { color: var(--diff-add-fg); }
  .uni-row.del .sign { color: var(--diff-del-fg); }

  .code {
    white-space: pre;
    padding: 0 14px 0 6px;
    flex: 1;
  }
  .wrap-mode .code {
    white-space: pre-wrap;
    word-break: break-word;
  }

  /* Side-by-Side Split Diff */
  .split-header {
    padding: 0 12px;
    background: var(--diff-hunk-bg);
    color: var(--diff-hunk-fg);
    font-size: 11px;
    border-top: 1px solid var(--border);
    border-bottom: 1px solid var(--border);
  }
  .split-row {
    display: grid;
    grid-template-columns: 1fr 1fr;
    width: 100%;
    min-width: 780px;
  }
  .split-cell {
    display: flex;
    min-width: 0;
    overflow: hidden;
    border-right: 1px solid var(--border);
  }
  .split-cell:last-child {
    border-right: 0;
  }
  .split-cell.del { background: var(--diff-del-bg); }
  .split-cell.add { background: var(--diff-add-bg); }
  .split-cell.empty { background: var(--surface-1); opacity: 0.55; }
  .split-cell.del .gutter { background: var(--diff-del-gutter); color: var(--diff-del-fg); }
  .split-cell.add .gutter { background: var(--diff-add-gutter); color: var(--diff-add-fg); }

  .empty-state {
    height: 100%;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    padding: 32px 24px;
    text-align: center;
    color: var(--fg-muted);
    font-family: var(--font-sans);
  }
  .empty-title {
    font-size: 13px;
    font-weight: 600;
    color: var(--fg);
  }
  .empty-sub {
    max-width: 400px;
    font-size: 12px;
    color: var(--fg-muted);
    line-height: 1.55;
  }
</style>
