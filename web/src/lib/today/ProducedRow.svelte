<script>
  import { openRef, ago, kindIcon } from '../store.svelte.js';
  import Icon from '../ui/Icon.svelte';
  import { rowKey } from './rowkey.js';

  let { it } = $props();
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_to_interactive_role -->
<li class="row click" role="button" tabindex="0" onkeydown={rowKey} onclick={() => openRef(it.ref)}>
  <span class="ic"><Icon name={kindIcon[it.kind] || 'check'} size={13} /></span>
  <div class="txt"><span class="hi">{it.title}</span>{#if it.sub}<span class="sub">{it.origin === 'request' ? '↳ ' : ''}{it.sub}</span>{/if}</div>
  <span class="when mute sm">{ago(it.at)}</span>
</li>

<style>
  .row { display: flex; align-items: center; gap: 8px; padding: 7px 10px; border-bottom: 1px solid var(--line); }
  .row:last-child { border-bottom: none; }
  .row.click { cursor: pointer; }
  .row.click:hover { background: var(--bg-1); }
  .ic { flex: none; display: flex; color: var(--fg-mute); }
  .txt { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 1px; }
  .txt .hi { font-size: var(--fs-sm); color: var(--fg-hi); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .txt .sub { font-size: 11px; color: var(--fg-dim); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .when { flex: none; white-space: nowrap; }
</style>
