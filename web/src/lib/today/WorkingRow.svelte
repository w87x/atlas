<script>
  import { S, go, ago } from '../store.svelte.js';
  import Glyph from '../ui/Glyph.svelte';
  import { rowKey } from './rowkey.js';

  let { w } = $props();
  // live run per task id, so a "working on now" row can show its context-compaction count as it happens
  const runByTask = $derived.by(() => {
    const m = {};
    for (const r of Object.values(S.runs)) if (r.task) m[r.task] = r;
    return m;
  });
  const compactions = $derived(runByTask[w.task_id]?.compactions);
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
<li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => { go('tasks'); S.selectedTask = w.task_id; }}>
  <span class="ic ok"><Glyph name={w.agent} size={14} /></span>
  <div class="txt"><span class="hi">{w.title || 'working…'}</span><span class="sub">atlas</span></div>
  {#if w.idle_s > 300}<span class="quiet" title="no model call, tool call or output for a while — it may be stuck">quiet {Math.round(w.idle_s / 60)}m</span>{/if}
  {#if compactions}<span class="compact-badge" title="{compactions} context compaction{compactions === 1 ? '' : 's'} — this task's context was getting long and was condensed">⟲ {compactions}</span>{/if}
  <span class="when mute sm">{ago(w.started)}</span>
</li>

<style>
  .row { display: flex; align-items: center; gap: 8px; padding: 7px 10px; border-bottom: 1px solid var(--line); }
  .row:last-child { border-bottom: none; }
  .row.click { cursor: pointer; }
  .row.click:hover { background: var(--bg-1); }
  .ic { flex: none; display: flex; color: var(--fg-mute); }
  .ic.ok { color: var(--ok); }
  .txt { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
  .txt .hi { font-size: var(--fs-sm); color: var(--fg-hi); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .txt .sub { font-size: 11px; color: var(--fg-dim); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .when { flex: none; white-space: nowrap; }
  .quiet { font-size: 10px; color: var(--attn); border: 1px solid var(--attn-dim); padding: 0 5px; white-space: nowrap; }
  .compact-badge { flex: none; font-size: 10px; color: var(--fg-mute); border: 1px solid var(--line-2); border-radius: var(--r); padding: 0 4px; }
</style>
