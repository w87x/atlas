<script>
  // Right panel for the chat page: task queue counts.
  import { S, go } from '../lib/store.svelte.js';
  import Panel from '../lib/ui/Panel.svelte';

  const st = $derived(S.status);
</script>

<Panel title="Queue">
  <div class="kv" title="tasks waiting for a free worker"><span>queued</span><b class="hi">{st?.queue ?? 0}</b></div>
  <div class="kv" title="tasks an assistant run is working on right now"><span>running</span><b class="hi">{st?.running ?? 0}</b></div>
  <div class="kv" title="tasks paused until you answer a question"><span>waiting for input</span><b class={st?.waiting ? 'attn' : 'hi'}>{st?.waiting ?? 0}</b></div>
  <div class="kv"><span>raw messages to digest</span><b class="hi">{st?.raw_pending ?? 0}</b></div>
  <button class="lnk" onclick={() => go('tasks')}>open task queue ›</button>
</Panel>

<style>
  .kv { display: flex; justify-content: space-between; font-size: var(--fs-sm); color: var(--fg-dim); }
</style>
