<script>
  import { S, call, selectChat, newChat, chatHasNew, confirmBox, ago, loadProjects } from './store.svelte.js';
  import { onMount } from 'svelte';
  import Icon from './ui/Icon.svelte';
  import ChatMerge from './ChatMerge.svelte';
  import ProjectManager from './ProjectManager.svelte';
  import Modal from './ui/Modal.svelte';
  import Button from './ui/Button.svelte';
  import Select from './ui/Select.svelte';
  import { chatRows } from './chatGroups.js';

  let { onpick } = $props();
  onMount(() => { loadProjects(); });
  let showArchived = $state(false);
  let selecting = $state(false); // merge mode: rows get checkboxes
  let ticked = $state({});
  let mergeOpen = $state(false);
  let projectsOpen = $state(false);
  // the one little button everything chat-structural hides behind: new, find, merge, projects.
  // Its items close the menu on click; find toggles the search row below the head.
  let menuOpen = $state(false);
  let findOpen = $state(false);
  let search = $state('');
  $effect(() => { if (!findOpen) search = ''; });
  let moving = $state(null);
  let moveProject = $state(0);
  const projectOptions = $derived([{ value: 0, label: 'No project' }, ...S.projects.filter((p) => p.status === 'active' && !p.hidden).map((p) => ({ value: p.id, label: p.name }))]);
  function moveDialog(c, e) { e.stopPropagation(); moving = c; moveProject = c.project_bank_id || 0; }
  async function moveChat() { if (!moving) return; const c = moving; const ok = await call('chats.update', { id: c.id, project_bank_id: Number(moveProject) }); if (ok) { moving = null; toast('Chat project updated'); } }
  const tickedIds = $derived(Object.entries(ticked).filter(([, v]) => v).map(([k]) => Number(k)));
  function toggleSelect() { selecting = !selecting; ticked = {}; }
  // the hover card: where the row is, so the card sits beside it (fixed, so the scrolling list does not clip it)
  let tip = $state(null);
  function showTip(c, e) { const r = e.currentTarget.getBoundingClientRect(); tip = { c, x: Math.min(r.right + 6, window.innerWidth - 270), y: Math.max(6, Math.min(r.top, window.innerHeight - 150)) }; }
  // touch has no hover: a long press shows the card (and swallows the tap that ends it); the row actions are always visible (see the css)
  let pressTimer, longPressed = false;
  function pressStart(c, e) { if (e.pointerType !== 'touch') return; longPressed = false; const el = e.currentTarget; pressTimer = setTimeout(() => { longPressed = true; showTip(c, { currentTarget: el }); }, 450); }
  function pressEnd() { clearTimeout(pressTimer); }
  let archived = $state([]);
  $effect(() => { if (showArchived) call('chats.list', { archived: true }, { quiet: true }).then((r) => (archived = (r || []).filter((c) => c.archived))); });
  const label = (c) => c.title || (c.topic ? 'New chat' : 'Main');
  const rows = $derived(showArchived ? archived : S.chats);
  const visible = $derived(chatRows(rows, S.projects, search));
  const projectName = (c) => S.projects.find((p) => p.id === c.project_bank_id)?.name || (c.project || '').replace(/^project:/, '');
  // A chat name can be much more useful than the few characters that fit in a
  // compact row. The ticker keeps that density while making the selected (or
  // hovered) caption readable without opening a card.
  const tickerChat = $derived(tip?.c || rows.find((c) => c.topic === S.chatTopic) || rows[0]);
  const tickerText = $derived(tickerChat ? `${label(tickerChat)}${projectName(tickerChat) ? ' · ' + projectName(tickerChat) : ''}` : '');
  const tickerRolls = $derived(tickerText.length > 34);
  async function open(c) { if (selecting) { ticked[c.id] = !ticked[c.id]; return; } await selectChat(c.topic); onpick?.(); }
  async function undo(c, e) { e.stopPropagation(); if (await call('chats.unmerge', { id: c.id })) { showArchived = false; } }
  async function create(project = 0) { await newChat('', project); onpick?.(); }
  async function archiveRow(c, e) { e.stopPropagation(); await call('chats.update', { id: c.id, archived: true }); if (S.chatTopic === c.topic) selectChat(''); }
  async function deleteRow(c, e) {
    e.stopPropagation();
    if (await confirmBox({ title: 'Delete chat', text: `Delete “${c.title || 'New chat'}” with all its messages? Facts already learned from it stay in memory.`, ok: 'Delete', danger: true })) await call('chats.delete', { id: c.id });
  }
  async function restore(c) { await call('chats.update', { id: c.id, archived: false }); showArchived = false; }
</script>

<aside class="chats">
  {#if menuOpen}<div class="mback" onclick={() => (menuOpen = false)} oncontextmenu={(e) => e.preventDefault()}></div>{/if}
  <div class="head">
    {#if selecting}
      <div class="msel"><button type="button" class="mgo" disabled={tickedIds.length < 2} onclick={() => (mergeOpen = true)}>Merge {tickedIds.length || ''} chats…</button><button type="button" class="mx" onclick={toggleSelect}>cancel</button></div>
    {:else}
      <span class="sm mute hlbl">Chats</span>
      <span class="grow"></span>
      <button type="button" class="mbtn" onclick={() => (menuOpen = !menuOpen)} title="New chat · find · merge · projects" aria-label="Chat actions" aria-expanded={menuOpen}>
        <Icon name="plus" size={11} /><span class="caret"></span>
      </button>
      {#if menuOpen}
        <div class="mnu" role="menu">
          <button type="button" role="menuitem" onclick={() => { menuOpen = false; create(); }}>New chat</button>
          <button type="button" role="menuitem" onclick={() => { menuOpen = false; findOpen = !findOpen; }} aria-checked={findOpen} title="Search chats and projects">{findOpen ? 'Hide find' : 'Find chats…'}</button>
          {#if S.chats.length >= 2 && !showArchived}
            <button type="button" role="menuitem" onclick={() => { menuOpen = false; toggleSelect(); }}>Merge chats…</button>
          {/if}
          <button type="button" role="menuitem" onclick={() => { menuOpen = false; projectsOpen = true; }}>Projects…</button>
        </div>
      {/if}
    {/if}
  </div>
  {#if findOpen}
    <div class="find"><input bind:value={search} aria-label="Search chats and projects" placeholder="Find chats or projects…" /></div>
  {/if}
  {#if tickerText}
    <div class="ticker" title={tickerText} aria-label={'Selected chat: ' + tickerText}>
      <span class:roll={tickerRolls}><b>{tickerText}</b>{#if tickerRolls}<b aria-hidden="true">{tickerText}</b>{/if}</span>
    </div>
  {/if}
  <div class="list scroll" onscroll={() => (tip = null)}>
    {#snippet chatRow(c)}
    <div class="ci" class:on={!showArchived && !selecting && c.topic === S.chatTopic} class:busy={!!S.chatBusy[c.topic]} class:hasnew={chatHasNew(c)} role="button" tabindex="0"
        onclick={() => { if (longPressed) { longPressed = false; return; } tip = null; showArchived ? restore(c) : open(c); }}
        onpointerdown={(e) => pressStart(c, e)} onpointerup={pressEnd} onpointercancel={pressEnd} onpointermove={pressEnd} oncontextmenu={(e) => { if (e.pointerType === 'touch' || longPressed) e.preventDefault(); }} onkeydown={(e) => (e.key === 'Enter' || e.key === ' ') && (showArchived ? restore(c) : open(c))}
        onmouseenter={(e) => showTip(c, e)} onmouseleave={() => (tip = null)} onfocus={(e) => showTip(c, e)} onblur={() => (tip = null)}>
        {#if selecting}<input type="checkbox" checked={!!ticked[c.id]} onclick={(e) => e.stopPropagation()} onchange={(e) => (ticked[c.id] = e.currentTarget.checked)} aria-label="select {label(c)}" />{/if}
        <i class="led"></i>
        <span class="t ellipsis" class:new={chatHasNew(c)}>{label(c)}</span>
        {#if c.topic && c.project_bank_id && projectName(c)}<span class="project-tag" title={projectName(c)}>{projectName(c)}</span>{/if}
        {#if showArchived && c.merged_into}<button type="button" class="undo" onclick={(e) => undo(c, e)}>undo</button>
        {:else if c.topic && !showArchived}<span class="acts"><button type="button" class="ibtn sm" title="Move to project" aria-label="Move to project" onclick={(e) => moveDialog(c, e)}>↗</button><button type="button" class="ibtn sm danger" title="Archive" aria-label="archive" onclick={(e) => archiveRow(c, e)}>▭</button><button type="button" class="ibtn sm danger" title="Delete" aria-label="delete" onclick={(e) => deleteRow(c, e)}>×</button></span>{/if}
      </div>
    {/snippet}
    {#each visible as c (c.id)}{@render chatRow(c)}{:else}<div class="sm mute pad">{search ? 'No matching chats' : showArchived ? 'No archived chats' : 'No chats yet'}</div>{/each}  </div>
  {#if tip}
    <div class="tip" style="left:{tip.x}px; top:{tip.y}px">
      <div class="tt">{label(tip.c)}</div>
      <div class="tm">{#if tip.c.project}<span class="chip">{tip.c.project.replace(/^project:/, '')}</span>{/if}{#if !tip.c.remember}<span class="chip warn">no memory</span>{/if}{#if S.chatBusy[tip.c.topic]}<span class="chip ok">working</span>{:else if chatHasNew(tip.c)}<span class="chip">new messages</span>{/if}<span>{ago(tip.c.last_at)} ago</span></div>
      <div class="tb">{showArchived && tip.c.merged_into ? 'merged into ' + (tip.c.merged_title || 'another chat') : tip.c.last_text || 'empty'}</div>
    </div>
  {/if}
  <button type="button" class="arch" onclick={() => (showArchived = !showArchived)}>{showArchived ? '‹ back to chats' : 'archived chats'}</button>
</aside>

<ChatMerge bind:open={mergeOpen} ids={tickedIds} />
<ProjectManager bind:open={projectsOpen} />
<Modal open={!!moving} onclose={() => (moving = null)} title="Move chat to project" width={440}>
  <div class="sm mute">Choose the project for “{moving?.title || 'New chat'}”. Its messages stay in the chat.</div>
  <Select bind:value={moveProject} options={projectOptions} searchable />
  {#snippet footer()}<Button variant="ghost" onclick={() => (moving = null)}>Cancel</Button><Button variant="primary" onclick={moveChat}>Move chat</Button>{/snippet}
</Modal>

<style>
  .find { padding: 5px 6px; border-bottom: 1px solid var(--line); }
  .find input { width: 100%; box-sizing: border-box; background: var(--bg); color: var(--fg); border: 1px solid var(--line-2); padding: 4px; font: inherit; font-size: var(--fs-sm); }
  .mback { position: fixed; inset: 0; z-index: 54; } /* click-away for the menu; the menu itself sits above it */
  .hlbl { letter-spacing: 0.08em; text-transform: uppercase; }
  .mbtn { display: inline-flex; align-items: center; gap: 2px; background: var(--bg-2); border: 1px solid var(--line-3); color: var(--fg-dim); padding: 2px 5px; cursor: pointer; position: relative; z-index: 55; }
  .mbtn:hover { border-color: var(--accent); color: var(--accent-hi); }
  .caret { width: 0; height: 0; border-left: 3px solid transparent; border-right: 3px solid transparent; border-top: 3.5px solid currentColor; margin-top: 2px; }
  .mnu { position: absolute; top: 100%; right: 6px; margin-top: 3px; min-width: 150px; background: var(--bg-1); border: 1px solid var(--line-3); box-shadow: 0 6px 20px rgba(0, 0, 0, 0.45); z-index: 55; display: flex; flex-direction: column; }
  .mnu button { background: none; border: 0; border-bottom: 1px solid var(--line-2); color: var(--fg-dim); text-align: left; padding: 5px 9px; font: inherit; font-size: var(--fs-sm); cursor: pointer; }
  .mnu button:last-child { border-bottom: 0; }
  .mnu button:hover { background: var(--bg-2); color: var(--fg-hi); }
  .ticker { height: 19px; overflow: hidden; display: flex; align-items: center; border-bottom: 1px solid var(--line-2); background: color-mix(in srgb, var(--bg-2) 75%, transparent); color: var(--fg-mute); font-size: 10px; line-height: 1; white-space: nowrap; }
  .ticker > span { display: inline-flex; align-items: center; min-width: 100%; padding: 0 7px; }
  .ticker b { font-weight: 500; }
  .ticker .roll { width: max-content; min-width: max-content; gap: 38px; padding-right: 38px; animation: ticker-roll 12s linear infinite; }
  .ticker .roll b + b { color: var(--fg-dim); }
  @keyframes ticker-roll { 0%, 12% { transform: translateX(0); } 88%, 100% { transform: translateX(calc(-50% - 19px)); } }
  @media (prefers-reduced-motion: reduce) { .ticker .roll { animation: none; } }
  .project-tag { flex: 0 1 auto; min-width: 0; max-width: 66px; padding: 1px 4px; border: 1px solid var(--line-2); border-radius: 3px; color: var(--fg-mute); font-size: 9px; line-height: 1.2; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .ci:hover .project-tag, .ci.on .project-tag { color: var(--accent-hi); border-color: var(--line-3); }
  .msel { display: flex; gap: 4px; margin-top: 4px; }
  .mgo { flex: 1; background: var(--accent-dim, var(--bg-3)); border: 1px solid var(--accent); color: var(--fg-hi); padding: 3px 6px; cursor: pointer; }
  .mgo:disabled { opacity: 0.5; cursor: default; }
  .mx, .undo { background: none; border: 0; color: var(--fg-mute); font-size: var(--fs-sm); cursor: pointer; }
  .mx:hover, .undo:hover { color: var(--fg); }
  .undo { border: 1px solid var(--line-2); padding: 0 4px; font-size: 10px; margin-left: auto; }
  .chats { width: 220px; flex: none; display: flex; flex-direction: column; min-height: 0; border: 1px solid var(--line); background: var(--panel-bg); }
  .head { padding: 6px; border-bottom: 1px solid var(--line); display: flex; align-items: center; gap: 6px; position: relative; }
  .list { flex: 1; min-height: 0; }
  .ci { padding: 0 6px 0 0; height: 24px; border-bottom: 1px solid var(--line-2); cursor: pointer; display: flex; align-items: center; gap: 7px; }
  .ci:hover { background: var(--bg-2); }
  .ci.on { background: var(--bg-3); }
  /* the status is one small rectangular LED on the left edge: dark at rest, lit on hover or when this is the open chat, pulsing while the chat works, amber when it has news */
  .led { flex: none; width: 4px; align-self: stretch; margin: 4px 0 4px 0; background: var(--line-3); transition: background 0.12s, box-shadow 0.12s; }
  .ci:hover .led, .ci.on .led { background: var(--accent); box-shadow: 0 0 6px var(--accent); }
  .ci.hasnew .led { background: var(--attn); box-shadow: 0 0 5px var(--attn); }
  .ci.busy .led { background: var(--ok, var(--accent)); animation: pls 1.1s ease-in-out infinite; }
  @keyframes pls { 50% { opacity: 0.35; } }
  .t { flex: 1; min-width: 0; color: var(--fg-dim); font-size: var(--fs-sm); }
  .ci:hover .t, .ci.on .t { color: var(--fg); }
  .t.new { color: var(--fg-hi); font-weight: 700; }
  .acts { display: none; gap: 3px; flex: none; }
  .ci:hover .acts, .ci:focus-within .acts { display: inline-flex; }
  .ci:hover .project-tag, .ci:focus-within .project-tag { display: none; }
  @media (hover: none) { .acts { display: inline-flex; } .ci { height: 34px; } }
  .ci input[type='checkbox'] { margin: 0 0 0 2px; }
  .tip { position: fixed; z-index: 60; width: 256px; pointer-events: none; background: var(--bg-1); border: 1px solid var(--line-3); box-shadow: 0 6px 20px rgba(0, 0, 0, 0.45); padding: 7px 9px; display: flex; flex-direction: column; gap: 4px; }
  .tt { color: var(--fg-hi); font-weight: 700; overflow-wrap: anywhere; }
  .tm { display: flex; flex-wrap: wrap; align-items: center; gap: 5px; font-size: 10.5px; color: var(--fg-mute); }
  .chip { border: 1px solid var(--line-3); padding: 0 4px; text-transform: uppercase; letter-spacing: 0.05em; font-size: 9.5px; color: var(--accent-hi); }
  .chip.warn { color: var(--attn); } .chip.ok { color: var(--ok, var(--accent)); }
  .tb { color: var(--fg-dim); font-size: var(--fs-sm); line-height: 1.4; display: -webkit-box; -webkit-line-clamp: 5; -webkit-box-orient: vertical; overflow: hidden; overflow-wrap: anywhere; }
  .arch { background: none; border: 0; border-top: 1px solid var(--line); color: var(--fg-mute); padding: 4px; font-size: var(--fs-sm); cursor: pointer; }
  .arch:hover { color: var(--fg); }
  .pad { padding: 8px; }
</style>
