<script>
  import ToolCall from './ToolCall.svelte';
  import RunText from './RunText.svelte';
  let { run, compact = false, oninspect = null } = $props();
</script>

{#if run.timeline?.length}
  {#each run.timeline as item}
    {#if item.kind === 'tool'}
      {#if compact}
        {#if oninspect && item.chat !== undefined && item.runKind !== 'quick' && item.callId != null}
          <button class="tool-line" class:failed={item.status === 'failed' || item.status === 'denied'} onclick={() => oninspect(item)} title="Show tool details in chat">▸ {item.tool} · {item.status}</button>
        {:else}
          <span class="tool-line" class:failed={item.status === 'failed' || item.status === 'denied'}>▸ {item.tool} · {item.status}</span>
        {/if}
      {:else}<ToolCall call={item} agentName={run.agent} />{/if}
    {:else if item.kind === 'note'}
      <div class="note">{item.text}</div>
    {:else}
      <div class="text">{item.text}</div>
    {/if}
  {/each}
{:else if run.buf?.trim()}
  <RunText text={run.buf} />
{:else}
  <span>{run.done ? '(finished)' : '…'}</span>
{/if}

<style>
  .tool-line { display: block; width: fit-content; max-width: 100%; border: 0; padding: 0 3px; color: var(--attn-hi); background: color-mix(in srgb, var(--attn) 12%, transparent); font: inherit; line-height: inherit; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; text-align: left; }
  button.tool-line { cursor: pointer; } button.tool-line:hover, button.tool-line:focus-visible { text-decoration: underline; }
  .tool-line.failed { color: var(--err, #e16d6d); }
  .text { white-space: pre-wrap; overflow-wrap: anywhere; }
  .note { color: var(--fg-mute); font-style: italic; }
</style>
