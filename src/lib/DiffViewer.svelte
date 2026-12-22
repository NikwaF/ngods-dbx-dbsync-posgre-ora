<script lang="ts">
  interface Props {
    path: string;
    mode: "diff" | "file";
    content: string;
    loading: boolean;
    staged?: boolean;
  }

  let { path, mode, content, loading, staged = false }: Props = $props();

  const lines = $derived.by(() => {
    if (!content) return [];
    const raw = content.replace(/\r\n/g, "\n").split("\n");
    if (raw.length > 0 && raw[raw.length - 1] === "") raw.pop();
    return raw.map((text, idx) => {
      let kind: "add" | "del" | "hunk" | "meta" | "ctx" = "ctx";
      if (mode === "diff") {
        if (text.startsWith("@@")) kind = "hunk";
        else if (
          text.startsWith("diff --git") ||
          text.startsWith("index ") ||
          text.startsWith("new file mode") ||
          text.startsWith("deleted file mode") ||
          text.startsWith("--- ") ||
          text.startsWith("+++ ")
        ) {
          kind = "meta";
        } else if (text.startsWith("+")) kind = "add";
        else if (text.startsWith("-")) kind = "del";
      }
      return { num: idx + 1, text, kind };
    });
  });
</script>

<div class="viewer">
  <header class="viewer-header">
    {#if path}
      <span class="file-path">{path}</span>
      <span class="dbx-badge">
        {mode === "diff" ? (staged ? "Staged Diff" : "Working Diff") : "SQL Preview"}
      </span>
    {:else}
      <span class="placeholder-title">No file selected</span>
    {/if}
  </header>

  <div class="viewer-body">
    {#if loading}
      <div class="empty">Loading…</div>
    {:else if !path}
      <div class="empty">
        Select a changed file on the left to inspect its SQL diff, or press <kbd>Ctrl+K</kbd> to fuzzy-find any schema object.
      </div>
    {:else if lines.length === 0}
      <div class="empty">No diff content available.</div>
    {:else}
      <table class="code-table">
        <tbody>
          {#each lines as line (line.num)}
            <tr class={["line", line.kind]}>
              <td class="ln">{line.num}</td>
              <td class="code">{line.text}</td>
            </tr>
          {/each}
        </tbody>
      </table>
    {/if}
  </div>
</div>

<style>
  .viewer {
    display: flex;
    flex-direction: column;
    height: 100%;
    min-height: 0;
    background: var(--color-background, Canvas);
  }
  .viewer-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 10px;
    padding: 8px 12px;
    border-bottom: 1px solid color-mix(in srgb, currentColor 12%, transparent);
    font-size: 12px;
    flex-shrink: 0;
  }
  .file-path {
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-weight: 600;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .placeholder-title {
    opacity: 0.6;
  }
  .viewer-body {
    flex: 1;
    overflow: auto;
    min-height: 0;
  }
  .empty {
    padding: 32px 24px;
    text-align: center;
    font-size: 13px;
    opacity: 0.65;
  }
  kbd {
    font-family: ui-monospace, monospace;
    font-size: 11px;
    padding: 2px 6px;
    border-radius: 4px;
    border: 1px solid color-mix(in srgb, currentColor 25%, transparent);
  }
  .code-table {
    width: 100%;
    border-collapse: collapse;
    font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
    font-size: 12px;
    line-height: 1.5;
  }
  .ln {
    width: 44px;
    min-width: 44px;
    text-align: right;
    padding: 0 8px 0 6px;
    opacity: 0.42;
    user-select: none;
    vertical-align: top;
  }
  .code {
    white-space: pre;
    padding: 0 12px 0 4px;
  }
  tr.add {
    background: rgba(22, 163, 74, 0.14);
  }
  tr.add .code {
    color: #22c55e;
  }
  tr.del {
    background: rgba(220, 38, 38, 0.14);
  }
  tr.del .code {
    color: #ef4444;
  }
  tr.hunk {
    background: rgba(59, 130, 246, 0.12);
    color: #60a5fa;
  }
  tr.meta {
    opacity: 0.58;
  }
</style>
