<script>
  import Glyph from './ui/Glyph.svelte';
  import { displayValue } from './toolActivity.js';
  let { call, agentName = '', compact = false } = $props();
  const fields = $derived(call.values ? Object.entries(call.values) : []);
  const preview = $derived(fields.slice(0, 2).map(([k, v]) => `${k.replaceAll('_', ' ')}: ${displayValue(v).replace(/\s+/g, ' ')}`).join(' · ') || call.fallback || '');
  const duration = $derived(Number.isFinite(call.ms) ? (call.ms < 1000 ? `${call.ms} ms` : `${(call.ms / 1000).toFixed(1)} s`) : '');
  const label = $derived(({ running: 'running', done: 'done', failed: 'failed', denied: 'denied', skipped: 'skipped' })[call.status] || 'running');
</script>

<details class="tool-card" class:compact class:failed={call.status === 'failed' || call.status === 'denied'} open={call.status === 'running' && !!call.values?.code && call.tool === 'core_script'}>
  <summary class="head">
    <span class="icon"><Glyph name={call.agent} size={12} /></span>
    <span class="agent">{call.agent_display || agentName || call.agent}</span>
    <span class="chevron">›</span>
    <span class="name">{call.tool}</span>
    {#if preview}<span class="preview">{preview}</span>{/if}
    <span class="spacer"></span>
    {#if call.repaired}<span class="repaired" title="Arguments were repaired before execution">repaired</span>{/if}
    <span class="state" class:running={call.status === 'running'}><span class="dot"></span>{label}</span>
    {#if duration && call.status !== 'running'}<span class="duration">{duration}</span>{/if}
  </summary>
  <!-- core_script is the one tool whose argument IS the content: the program gets its own monospace
       block (the server gives it a much larger preview budget than other arguments) and the card
       stays open while it runs — closing it would hide exactly what the user came to watch. -->
  {#if call.tool === 'core_script' && typeof call.values?.code === 'string'}
    <pre class="code">{call.values.code}</pre>
  {:else if fields.length}
    <dl class="fields">
      {#each fields as [key, value] (key)}
        <div class="field"><dt title={key}>{key.replaceAll('_', ' ')}</dt><dd class:complex={value !== null && typeof value === 'object'}>{displayValue(value)}</dd></div>
      {/each}
    </dl>
  {:else if call.fallback}
    <div class="fallback">{call.fallback}</div>
  {:else}
    <div class="empty">No parameters</div>
  {/if}
  {#if call.truncated}<div class="hint">Preview shortened</div>{/if}
  {#if call.result}<div class="result"><div class="result-label">Result</div><pre>{call.result}</pre></div>{/if}
  {#if call.error}<div class="error">{call.error}</div>{/if}
</details>

<style>
  .tool-card { margin-left: 22px; max-width: 720px; min-width: 0; border: 1px solid var(--line-2); border-left: 2px solid var(--attn-dim); background: var(--bg-1); color: var(--fg-dim); font-size: var(--fs-sm); }
  .tool-card.compact { margin: 3px 0; max-width: none; }
  .compact .agent { display: none; } .compact .fields { max-height: 135px; }
  .tool-card.failed { border-left-color: var(--err, #e16d6d); }
  .head { cursor: pointer; list-style: none; display: flex; align-items: center; gap: 6px; min-width: 0; padding: 3px 8px; background: var(--bg-2); }
  .head::-webkit-details-marker { display: none; }
  .preview { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--fg-mute); min-width: 0; flex: 0 1000 auto; }
  .icon { display: flex; color: var(--fg-mute); } .agent { color: var(--fg-mute); } .chevron { color: var(--fg-faint); }
  /* The name is one solid token, never broken: overflow-wrap:anywhere made the flex minimum
     width of this span a single character, so a long arguments preview squeezed the column to a
     few pixels and the name wrapped letter-by-letter. The preview above carries shrink factor
     1000, so it absorbs all squeezing first and ellipsizes; the name ellipsizes too, but only
     when the row cannot fit the name at any width. */
  .name { color: var(--attn-hi); font-weight: 700; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; min-width: 0; overflow-wrap: normal; flex: 0 1 auto; } .spacer { flex: 1; }
  .state, .duration, .repaired { flex: none; font-size: 10px; color: var(--fg-mute); white-space: nowrap; }
  .state { display: flex; align-items: center; gap: 4px; text-transform: uppercase; letter-spacing: .04em; }
  .dot { width: 6px; height: 6px; background: var(--fg-faint); border-radius: 50%; } .running .dot { background: var(--attn); box-shadow: 0 0 6px var(--attn); }
  .failed .state { color: var(--err, #e16d6d); }
  .fields { margin: 0; padding: 4px 8px 5px; max-height: 240px; overflow: auto; }
  .field { display: grid; grid-template-columns: minmax(70px, 135px) minmax(0, 1fr); gap: 10px; padding: 2px 0; }
  /* break-word (not anywhere): long values wrap at word boundaries first and only break
     mid-token when a single token is longer than the line — anywhere made every unbroken
     string wrap at arbitrary bytes. */
  dt { color: var(--fg-mute); overflow-wrap: break-word; } dd { margin: 0; color: var(--fg); white-space: pre-wrap; overflow-wrap: break-word; }
  dd.complex { font-family: var(--mono, monospace); font-size: 11px; color: var(--fg-dim); }
  .result { border-top: 1px solid var(--line); padding: 4px 8px; }
  .code { margin: 0; padding: 4px 8px; max-height: 260px; overflow: auto; white-space: pre-wrap; overflow-wrap: break-word; font-family: var(--mono, monospace); font-size: 11px; color: var(--fg); }
  .result-label { color: var(--fg-mute); font-size: 10px; text-transform: uppercase; }
  .result pre { margin: 3px 0; max-height: 220px; overflow: auto; white-space: pre-wrap; overflow-wrap: break-word; color: var(--fg); font: inherit; }
  .fallback, .empty, .hint, .error { padding: 4px 8px; white-space: pre-wrap; overflow-wrap: break-word; }
  .empty, .hint { color: var(--fg-faint); } .error { color: var(--err, #e16d6d); border-top: 1px solid var(--line); }
  @media (max-width: 600px) { .tool-card { margin-left: 8px; } .agent { display: none; } .field { grid-template-columns: minmax(64px, 92px) minmax(0, 1fr); gap: 6px; } }
</style>
