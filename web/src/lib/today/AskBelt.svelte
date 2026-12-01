<script>
  import AskCard from '../AskCard.svelte';

  let { cards, more } = $props();
</script>

{#each cards as a (a.id)}<div class="acard" id="ask-{a.id}"><AskCard ask={a} /></div>{/each}
{#if more > 0}<div class="bmore mute sm">+{more} more question{more === 1 ? '' : 's'} in the bar above</div>{/if}

<style>
  /* pending-ask cards: the same attn box look as the chat's inline ask rows and App's askbar */
  .acard { border: 1px solid var(--attn-dim); background: var(--attn-bg); padding: 8px 10px; }
  .bmore { padding: 0 2px; }
</style>
