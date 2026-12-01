<script>
  import { S, call, toast, go, ago } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Icon from '../ui/Icon.svelte';

  let { it } = $props();
  const me = $derived(S.status?.name || 'Atlas');
  async function askTodo() {
    if (await call('chat.send', { text: `todo: ${it.text} — what's the status? Work it if it still matters, and tell me where it stands.`, topic: '' })) {
      toast(`Asking ${me} about ${it.text}`);
      go('chat');
    }
  }
</script>

<li class="row">
  <span class="ic"><Icon name="tasks" size={13} /></span>
  <div class="txt"><span class="hi">{it.text}</span>{#if it.note}<span class="sub">{it.note}</span>{/if}</div>
  <Button size="sm" variant="ghost" title={`Ask ${me} about this`} onclick={askTodo}>Ask</Button>
  <span class="when mute sm">{ago(it.created_at)}</span>
</li>

<style>
  .row { display: flex; align-items: center; gap: 8px; padding: 7px 10px; border-bottom: 1px solid var(--line); }
  .row:last-child { border-bottom: none; }
  .ic { flex: none; display: flex; color: var(--fg-mute); }
  .txt { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
  .txt .hi { font-size: var(--fs-sm); color: var(--fg-hi); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .txt .sub { font-size: 11px; color: var(--fg-dim); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .when { flex: none; white-space: nowrap; }
</style>
