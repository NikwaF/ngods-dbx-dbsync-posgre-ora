<script lang="ts">
  import Icon from "./Icon.svelte";

  interface Props {
    open: boolean;
    title: string;
    message: string;
    confirmLabel?: string;
    danger?: boolean;
    onConfirm: () => void;
    onCancel: () => void;
  }

  let {
    open,
    title,
    message,
    confirmLabel = "Confirm",
    danger = false,
    onConfirm,
    onCancel,
  }: Props = $props();

  let backdropMouseDown = false;

  $effect(() => {
    if (!open) return;
    function onKey(e: KeyboardEvent) {
      if (e.key === "Escape") {
        e.preventDefault();
        onCancel();
      }
    }
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });
</script>

{#if open}
  <div
    class="backdrop"
    role="presentation"
    onmousedown={(e) => {
      backdropMouseDown = e.target === e.currentTarget;
    }}
    onclick={(e) => {
      if (backdropMouseDown && e.target === e.currentTarget) onCancel();
      backdropMouseDown = false;
    }}
  >
    <div class="dialog" role="alertdialog" aria-modal="true" aria-label={title}>
      <div class="dialog-head">
        {#if danger}
          <span class="danger-icon"><Icon name="alert" size={16} /></span>
        {/if}
        <h3>{title}</h3>
      </div>
      <p>{message}</p>
      <div class="actions">
        <button class="btn btn-ghost" type="button" onclick={onCancel}>Cancel</button>
        <button
          class={["btn", danger ? "btn-danger" : "btn-primary"]}
          type="button"
          onclick={onConfirm}
        >
          {confirmLabel}
        </button>
      </div>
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
    align-items: center;
    justify-content: center;
    z-index: 95;
    padding: 16px;
  }
  .dialog {
    width: min(440px, 100%);
    padding: 16px 18px;
    border-radius: var(--radius-lg);
    box-shadow: var(--shadow-modal);
    background: var(--surface-elevated);
  }
  .dialog-head {
    display: flex;
    align-items: center;
    gap: 8px;
    margin-bottom: 8px;
  }
  .danger-icon {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 26px;
    height: 26px;
    border-radius: 6px;
    background: var(--danger-soft);
    color: var(--danger);
    flex-shrink: 0;
  }
  h3 {
    margin: 0;
    font-size: 14px;
    font-weight: 600;
  }
  p {
    margin: 0 0 16px;
    font-size: 12.5px;
    color: var(--fg-muted);
    line-height: 1.5;
    white-space: pre-wrap;
  }
  .actions {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
</style>
