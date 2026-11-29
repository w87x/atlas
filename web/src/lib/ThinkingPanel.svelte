<script>
  // Old-CRT green-on-black view of what Atlas is thinking. Three lines high, newest at the
  // bottom with the cursor: older lines scroll off the top. A pending question takes the panel
  // over in the attention colour.
  import { S, activeRuns, fmtTokens, setActivityMode, selectChat } from './store.svelte.js';
  import AskCard from './AskCard.svelte';
  import Led from './ui/Led.svelte';
  import Glyph from './ui/Glyph.svelte';
  import RunTimeline from './RunTimeline.svelte';
  import { tick } from 'svelte';

  const runs = $derived(activeRuns());
  const run = $derived(runs[runs.length - 1]); // the single agent: the latest run
  // tool approvals stay here; a clarification question is shown in the chat itself (see Chat.svelte)
  const confirms = $derived(S.asks.filter((a) => a.kind === 'confirm'));
  const ask = $derived(confirms[0]);
  async function inspect(item) {
    if (item.chat !== S.chatTopic) await selectChat(item.chat);
    setActivityMode('tools');
    await tick();
    const card = document.querySelector(`[data-tool-run="${item.run}"][data-tool-call="${item.callId}"] details`);
    if (card) { card.open = true; card.scrollIntoView({ block: 'center', behavior: 'smooth' }); }
  }
  const stick = (node) => { const f = () => (node.scrollTop = node.scrollHeight); f(); return { update: f }; };
</script>

<div class="crt" class:attn={!!ask}>
  {#if ask}
    <div class="askwrap"><AskCard {ask} />{#if confirms.length > 1}<div class="more">+{confirms.length - 1} more waiting</div>{/if}</div>
  {:else if runs.length === 0}
    <div class="idle"><Led state="standby" pulse size={8} /> STANDBY</div>
  {:else if run}
    <div class="col">
      <div class="hd">
        <span class="nm"><Led state={run.done ? 'off' : run.phase === 'thinking' ? 'standby' : 'ok'} live={run.live} liveMs={run.liveMs} size={6} /> <Glyph name={run.agent} /> {run.agent}</span>
        <span class="tk">{fmtTokens(run.tokens_in)}↑ {fmtTokens(run.tokens_out)}↓</span>
      </div>
      <div class="body" use:stick={run.buf}><div class="txt"><RunTimeline {run} compact oninspect={inspect} /></div></div>
    </div>
  {/if}
</div>

<style>
  .crt {
    position: relative; flex: none; background: radial-gradient(ellipse at center, color-mix(in srgb, rgb(var(--rgb-fg)) 9%, #000) 0%, color-mix(in srgb, rgb(var(--rgb-fg)) 2%, #000) 100%);
    border: 1px solid var(--line-3); box-shadow: inset 0 0 22px rgb(var(--rgb-fg) / 0.1), var(--glow-sm);
    padding: 4px 8px 5px; overflow: hidden;
  }
  .crt::after { content: ''; position: absolute; inset: 0; pointer-events: none; background: repeating-linear-gradient(to bottom, rgba(0, 0, 0, 0) 0, rgba(0, 0, 0, 0) 2px, rgba(0, 0, 0, 0.22) 3px); mix-blend-mode: multiply; }
  .crt.attn { border-color: var(--attn); box-shadow: inset 0 0 22px rgb(var(--rgb-attn) / 0.12), var(--glow-attn); background: radial-gradient(ellipse at center, color-mix(in srgb, rgb(var(--rgb-attn)) 9%, #000) 0%, color-mix(in srgb, rgb(var(--rgb-attn)) 2%, #000) 100%); }
  .idle { color: var(--accent); text-shadow: var(--glow-accent); letter-spacing: 0.2em; font-size: 10.5px; line-height: 1.45; height: calc(3 * 1.45 * 10.5px + 16px); display: flex; align-items: flex-start; gap: 8px; padding-top: 1px; }
  .idle :global(.led) { margin-top: 3px; }
  .col { min-width: 0; }
  .hd { display: flex; justify-content: space-between; gap: 6px; font-size: 10.5px; color: var(--fg-mute); letter-spacing: 0.06em; text-transform: uppercase; white-space: nowrap; }
  .nm { color: var(--fg-dim); font-weight: 700; overflow: hidden; text-overflow: ellipsis; }
  .body { height: calc(3 * 1.45 * 10.5px); overflow: auto; scrollbar-width: thin; }
  .txt { color: var(--fg-dim); font-size: 10.5px; text-shadow: 0 0 4px rgb(var(--rgb-fg) / 0.28); word-break: break-word; line-height: 1.45; }
  .more { color: var(--fg-mute); font-size: 10.5px; text-align: right; }
  .askwrap { min-height: calc(3 * 1.45em + 12px); display: flex; flex-direction: column; justify-content: center; gap: 4px; }
</style>
