<script>
  // Full-screen "thinking wall": Atlas's live run, big enough to actually read. Same
  // old-CRT look as the chat's thinking panel, but full-screen.
  import { S, activeRuns, fmtTokens, call } from './store.svelte.js';
  import Button from './ui/Button.svelte';
  import Led from './ui/Led.svelte';
  import Glyph from './ui/Glyph.svelte';
  import RunTimeline from './RunTimeline.svelte';
  const standalone = new URLSearchParams(location.search).get('view') === 'wall';
  function popOut() { window.open(location.origin + '/?view=wall', 'assistant-wall', 'popup,width=1400,height=900'); S.wallOpen = false; }

  let now = $state(Date.now());
  $effect(() => {
    const i = setInterval(() => (now = Date.now()), 1000); // the memory tile's elapsed counter
    return () => clearInterval(i);
  });
  // a window opened mid-pass missed the memory.step event: sync the stage once from the server,
  // then live events carry it. Quiet errors — the wall works fine without the tile.
  $effect(() => {
    if (!S.wallOpen && !standalone) return;
    call('memory.status', {}, { quiet: true }).then((r) => {
      const step = r?.status?.step || '';
      S.mem.step = step;
      S.mem.at = step ? Date.now() : 0;
    }).catch(() => {});
  });

  const runs = $derived(activeRuns());
  // every live run gets its own tile — one chat thinking next to another one, a task beside them
  // (oldest first, capped for sanity); when all is quiet, the most recent finished run keeps the
  // wall lit exactly as it always did
  const shown = $derived.by(() => {
    const live = runs.filter((r) => !r.done).sort((a, b) => a.id - b.id).slice(0, 9);
    return live.length ? live : runs.filter((r) => r.done).sort((a, b) => b.id - a.id).slice(0, 1);
  });
  const blanks = $derived(runs.length ? 0 : 1);
  // the memory loop's background work is not a run (no run id, no timeline) — it gets its own tile:
  // the stage it is in, counting aloud, pulsing while model calls are in flight. Without it a long
  // dreaming or digest pass was invisible while the aux model worked.
  const memWorking = $derived(S.mem.step && !['', 'idle'].includes(S.mem.step));
  const memSecs = $derived(memWorking ? Math.max(0, Math.round((now - S.mem.at) / 1000)) : 0);
  const memLive = $derived(memWorking && S.llm.active > 0);

  function onKey(e) { if (S.wallOpen && !standalone && e.key === 'Escape') { e.preventDefault(); S.wallOpen = false; } }
  $effect(() => { window.addEventListener('keydown', onKey); return () => window.removeEventListener('keydown', onKey); });
  const stick = (node) => { const f = () => (node.scrollTop = node.scrollHeight); f(); return { update: f }; };
</script>

{#if S.wallOpen}
  <div class="wall">
    <div class="top">
      <span class="ttl"><Led state={runs.some((r) => !r.done) ? 'ok' : 'standby'} pulse={runs.some((r) => !r.done)} size={8} /> THINKING</span>
      <span class="sm mute">{runs.filter((r) => !r.done).length} working</span>
      <span class="grow"></span>
      {#if !standalone}<Button size="sm" variant="ghost" title="open the wall in its own window (for a second display)" onclick={popOut}>⧉ new window</Button>
      <Button size="sm" variant="ghost" title="close (Esc)" onclick={() => (S.wallOpen = false)}>✕</Button>{/if}
    </div>
    <div class="grid">
      {#each shown as r (r.id)}
        <div class="tile" class:done={r.done} title="Atlas's live view">
          <div class="hd">
            <span class="nm"><Led state={r.done ? 'off' : r.waiting ? 'attention' : r.phase === 'thinking' ? 'standby' : 'ok'} live={r.live} liveMs={r.liveMs} size={7} /> <Glyph name={r.agent} /> {r.agent}</span>
            <span class="tk">{r.task || ''}{r.task ? ' · ' : ''}{fmtTokens(r.tokens_in)}↑ {fmtTokens(r.tokens_out)}↓</span>
          </div>
          <div class="body" use:stick={r.buf}><div class="txt"><RunTimeline run={r} compact /><span class="cur">▌</span></div></div>
        </div>
      {/each}
      {#if memWorking}
        <div class="tile mem" title="The memory loop's background work — it is not a run, but it thinks too">
          <div class="hd">
            <span class="nm"><Led state={memLive ? 'ok' : 'standby'} live={memLive} size={7} /> <Glyph name="Atlas" /> memory</span>
            <span class="tk">{memSecs}s{memLive ? ' · model generating' : ''}</span>
          </div>
          <div class="body"><div class="txt">{S.mem.step}…</div></div>
        </div>
      {/if}
      {#each Array(blanks) as _, i (i)}<div class="tile empty"><span class="mute sm">idle</span></div>{/each}
    </div>
  </div>
{/if}

<style>
  .wall { position: fixed; inset: 0; z-index: 150; display: flex; flex-direction: column; gap: 8px;
    /* keep clear of the clock / notch / home indicator (iOS): the safe-area insets, plus the floor App.svelte sets for a plain Safari tab */
    padding: calc(10px + max(env(safe-area-inset-top), var(--ios-safari-top-floor, 0px))) calc(10px + env(safe-area-inset-right)) calc(10px + env(safe-area-inset-bottom)) calc(10px + env(safe-area-inset-left)); background: radial-gradient(ellipse at center, color-mix(in srgb, rgb(var(--rgb-fg)) 9%, #000) 0%, color-mix(in srgb, rgb(var(--rgb-fg)) 2%, #000) 100%); }
  .top { display: flex; align-items: center; gap: 12px; flex: none; }
  .ttl { color: var(--accent); letter-spacing: 0.25em; font-size: 12px; text-shadow: var(--glow-accent); display: inline-flex; gap: 8px; align-items: center; }
  .grid { flex: 1; min-height: 0; display: grid; gap: 8px; grid-template-columns: repeat(auto-fit, minmax(min(430px, 100%), 1fr)); }
  .tile { position: relative; min-width: 0; min-height: 0; display: flex; flex-direction: column; border: 1px solid var(--line-3); background: color-mix(in srgb, rgb(var(--rgb-fg)) 4%, rgba(0,0,0,0.85)); box-shadow: inset 0 0 18px rgb(var(--rgb-fg) / 0.08); padding: 6px 9px; overflow: hidden; }
  .tile.done { opacity: 0.55; }
  .tile.empty { align-items: center; justify-content: center; border-style: dashed; border-color: var(--line-2); box-shadow: none; background: transparent; }
  .tile::after { content: ''; position: absolute; inset: 0; pointer-events: none; background: repeating-linear-gradient(to bottom, rgba(0, 0, 0, 0) 0, rgba(0, 0, 0, 0) 2px, rgba(0, 0, 0, 0.2) 3px); mix-blend-mode: multiply; }
  .hd { display: flex; justify-content: space-between; gap: 8px; flex: none; font-size: 11px; color: var(--fg-mute); letter-spacing: 0.06em; text-transform: uppercase; white-space: nowrap; padding-bottom: 4px; border-bottom: 1px solid var(--line-2); }
  .nm { color: var(--fg-hi); font-weight: 700; overflow: hidden; text-overflow: ellipsis; }
  .tk { overflow: hidden; text-overflow: ellipsis; }
  .body { flex: 1; min-height: 0; overflow: auto; padding-top: 5px; scrollbar-width: none; }
  .body::-webkit-scrollbar { display: none; }
  .txt { color: var(--fg); font-size: 12px; line-height: 1.5; word-break: break-word; text-shadow: 0 0 4px rgb(var(--rgb-fg) / 0.28); }
  .cur { color: var(--accent); animation: blink 1s step-start infinite; }
  .tile.done .cur { display: none; }
  @keyframes blink { 50% { opacity: 0; } }
</style>
