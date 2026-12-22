<script lang="ts">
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
    <div class="dialog dbx-card" role="alertdialog" aria-modal="true" aria-label={title}>
      <h3>{title}</h3>
      <p>{message}</p>
      <div class="actions">
        <button class="dbx-btn dbx-btn--ghost" type="button" onclick={onCancel}>Cancel</button>
        <button
          class={["dbx-btn", danger ? "dbx-btn--danger" : "dbx-btn--primary"]}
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
    background: rgba(0, 0, 0, 0.45);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 90;
    padding: 16px;
  }
  .dialog {
    width: min(440px, 100%);
    padding: 18px;
    border-radius: 10px;
    box-shadow: 0 18px 48px rgba(0, 0, 0, 0.35);
    background: var(--color-background, #18181b);
  }
  h3 {
    margin: 0 0 8px;
    font-size: 15px;
  }
  p {
    margin: 0 0 16px;
    font-size: 13px;
    opacity: 0.85;
    line-height: 1.5;
    white-space: pre-wrap;
  }
  .actions {
    display: flex;
    justify-content: flex-end;
    gap: 8px;
  }
</style>
