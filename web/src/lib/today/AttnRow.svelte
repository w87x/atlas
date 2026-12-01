<script>
  import { openRef, ago, kindIcon } from '../store.svelte.js';
  import Button from '../ui/Button.svelte';
  import Icon from '../ui/Icon.svelte';
  import { rowKey } from './rowkey.js';

  let { it, onanswer, onreview, onchats, onack } = $props();
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
<li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => openRef(it.ref)}>
  <span class="ic attn"><Icon name={kindIcon[it.kind] || 'warn'} size={13} /></span>
  <div class="txt"><span class="hi">{it.title}</span>{#if it.sub}<span class="sub">{it.sub}</span>{/if}</div>
  {#if it.kind.startsWith('chat_')}
    <Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); onchats(Number(it.ref.slice(8)), true); }}>{ { chat_merge: 'Merge', chat_split: 'Move them', chat_archive: 'Archive', chat_retitle: 'Rename' }[it.kind] }</Button>
    <Button size="sm" variant="ghost" title="Not needed — it will not be suggested again" onclick={(e) => { e.stopPropagation(); onchats(Number(it.ref.slice(8)), false); }}>Dismiss</Button>
  {/if}
  {#if it.kind === 'waiting_input'}
    <Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); onanswer(Number(it.ref.slice(5))); }}>Answer</Button>
  {/if}
  {#if it.kind === 'partial' || it.kind === 'failed'}
    <Button size="sm" variant="accent" onclick={(e) => { e.stopPropagation(); onreview(Number(it.ref.slice(5))); }}>Review</Button>
    <Button size="sm" variant="ghost" title="I've seen it — remove from this list" onclick={(e) => { e.stopPropagation(); onack(Number(it.ref.slice(5))); }}>Dismiss</Button>
  {/if}
  <span class="when mute sm">{ago(it.at)}</span>
</li>

<style>
  .row { display: flex; align-items: center; gap: 8px; padding: 7px 10px; border-bottom: 1px solid var(--line); }
  .row:last-child { border-bottom: none; }
  .row.click { cursor: pointer; }
  .row.click:hover { background: var(--bg-1); }
  .ic { flex: none; display: flex; color: var(--fg-mute); }
  .ic.attn { color: var(--attn-hi); }
  .txt { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
  .txt .hi { font-size: var(--fs-sm); color: var(--fg-hi); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .txt .sub { font-size: 11px; color: var(--fg-dim); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .when { flex: none; white-space: nowrap; }
</style>
