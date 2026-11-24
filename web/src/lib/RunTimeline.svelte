<script>
  import ToolCall from './ToolCall.svelte';
  import RunText from './RunText.svelte';
  let { run, compact = false } = $props();
</script>

{#if run.timeline?.length}
  {#each run.timeline as item}
    {#if item.kind === 'tool'}
      <ToolCall call={item} agentName={run.agent} {compact} />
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
  .text { white-space: pre-wrap; overflow-wrap: anywhere; }
  .note { color: var(--fg-mute); font-style: italic; }
</style>
