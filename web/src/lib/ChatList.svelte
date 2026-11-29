<script>
  import { S, call, selectChat, newChat, chatHasNew, confirmBox, ago, loadProjects } from './store.svelte.js';
  import { onMount } from 'svelte';
  import Icon from './ui/Icon.svelte';
  import ChatMerge from './ChatMerge.svelte';
  import ProjectManager from './ProjectManager.svelte';
  import Modal from './ui/Modal.svelte';
  import Button from './ui/Button.svelte';
  import Select from './ui/Select.svelte';
  import { groupChats } from './chatGroups.js';

  let { onpick } = $props();
  onMount(() => { loadProjects(); });
  let showArchived = $state(false);
  let selecting = $state(false); // merge mode: rows get checkboxes
  let ticked = $state({});
  let mergeOpen = $state(false);
  let projectsOpen = $state(false);
  let collapsed = $state({});
  let search = $state('');
  let includeEmpty = $state(false);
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
  const grouped = $derived(groupChats(rows, S.projects, {search, includeEmpty: includeEmpty && !showArchived}));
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
  <div class="head">
    <button type="button" class="new" onclick={() => create()} title="Start a new chat: its own conversation, same memory"><Icon name="plus" size={11} /> New chat</button>
    {#if S.chats.length >= 2 && !showArchived}
      {#if selecting}
        <div class="msel"><button type="button" class="mgo" disabled={tickedIds.length < 2} onclick={() => (mergeOpen = true)}>Merge {tickedIds.length || ''} chats…</button><button type="button" class="mx" onclick={toggleSelect}>cancel</button></div>
      {:else}<button type="button" class="mlink" onclick={toggleSelect} title="Combine several chats into one">merge chats…</button>{/if}
    {/if}
    <button type="button" class="mlink manage" onclick={() => (projectsOpen = true)}>manage projects…</button>
  </div>
  <div class="find"><input bind:value={search} aria-label="Search chats and projects" placeholder="Find chats or projects…" /></div>
  <div class="list scroll" onscroll={() => (tip = null)}>
    {#snippet chatRow(c)}
    <div class="ci" class:on={!showArchived && !selecting && c.topic === S.chatTopic} class:busy={!!S.chatBusy[c.topic]} class:hasnew={chatHasNew(c)} role="button" tabindex="0"
        onclick={() => { if (longPressed) { longPressed = false; return; } tip = null; showArchived ? restore(c) : open(c); }}
        onpointerdown={(e) => pressStart(c, e)} onpointerup={pressEnd} onpointercancel={pressEnd} onpointermove={pressEnd} oncontextmenu={(e) => { if (e.pointerType === 'touch' || longPressed) e.preventDefault(); }} onkeydown={(e) => (e.key === 'Enter' || e.key === ' ') && (showArchived ? restore(c) : open(c))}
        onmouseenter={(e) => showTip(c, e)} onmouseleave={() => (tip = null)} onfocus={(e) => showTip(c, e)} onblur={() => (tip = null)}>
        {#if selecting}<input type="checkbox" checked={!!ticked[c.id]} onclick={(e) => e.stopPropagation()} onchange={(e) => (ticked[c.id] = e.currentTarget.checked)} aria-label="select {label(c)}" />{/if}
        <i class="led"></i>
        <span class="t ellipsis" class:new={chatHasNew(c)}>{label(c)}</span>
        {#if showArchived && c.merged_into}<button type="button" class="undo" onclick={(e) => undo(c, e)}>undo</button>
        {:else if c.topic && !showArchived}<span class="acts"><button type="button" class="ibtn sm" title="Move to project" aria-label="Move to project" onclick={(e) => moveDialog(c, e)}>↗</button><button type="button" class="ibtn sm danger" title="Archive" aria-label="archive" onclick={(e) => archiveRow(c, e)}>▭</button><button type="button" class="ibtn sm danger" title="Delete" aria-label="delete" onclick={(e) => deleteRow(c, e)}>×</button></span>{/if}
      </div>
    {/snippet}
    {#each grouped.main as c (c.id)}{@render chatRow(c)}{/each}
    {#if !showArchived || grouped.groups.length}
      <div class="section-label">Projects {#if !showArchived}<button type="button" class="showempty" onclick={() => (includeEmpty = !includeEmpty)}>{includeEmpty ? 'hide empty' : 'show empty'}</button>{/if}</div>
      {#if !grouped.groups.length}<div class="no-projects">No project chats yet</div>{/if}
    {/if}
    {#each grouped.groups as group (group.id)}
      <div class="grouphead">
        <button type="button" class="groupname" aria-expanded={!collapsed[group.id]} onclick={() => (collapsed[group.id] = !collapsed[group.id])} title={group.hidden ? 'Hidden project with chats' : group.name}><span class="arrow">{collapsed[group.id] ? '▸' : '▾'}</span><span class="ellipsis">{group.name}</span><span class="groupcount">{group.chats.length}</span></button>
        {#if !showArchived && group.canCreate}<button type="button" class="groupadd" title="New chat in {group.name}" aria-label="New chat in {group.name}" onclick={() => create(group.id)}>+</button>{/if}
      </div>
      {#if !collapsed[group.id]}{#each group.chats as c (c.id)}{@render chatRow(c)}{/each}{/if}
    {/each}
    {#if grouped.ungrouped.length}
      <div class="grouphead"><button type="button" class="groupname" aria-expanded={!collapsed.unassigned} onclick={() => (collapsed.unassigned = !collapsed.unassigned)} title="Chats that aren't assigned to a project"><span class="arrow">{collapsed.unassigned ? '▸' : '▾'}</span><span class="ellipsis">Unassigned</span><span class="groupcount">{grouped.ungrouped.length}</span></button></div>
      {#if !collapsed.unassigned}{#each grouped.ungrouped as c (c.id)}{@render chatRow(c)}{/each}{/if}
    {/if}
    {#if search && !grouped.main.length && !grouped.groups.length && !grouped.ungrouped.length}<div class="sm mute pad">No matching chats or projects</div>{:else if rows.length === 0 && !grouped.groups.length}<div class="sm mute pad">{showArchived ? 'no archived chats' : 'no chats'}</div>{/if}
  </div>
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
  .manage { display: block; }
  .find { padding: 5px 6px; border-bottom: 1px solid var(--line); }
  .find input { width: 100%; box-sizing: border-box; background: var(--bg); color: var(--fg); border: 1px solid var(--line-2); padding: 4px; font: inherit; font-size: var(--fs-sm); }
  .showempty { float: right; background: none; border: 0; padding: 0; color: var(--fg-mute); font: inherit; text-transform: none; letter-spacing: 0; cursor: pointer; }
  .showempty:hover { color: var(--fg-hi); }
  .section-label { padding: 6px 6px 3px; color: var(--fg-mute); font-size: 10px; letter-spacing: 0.08em; text-transform: uppercase; }
  .no-projects { padding: 2px 6px 5px; color: var(--fg-faint); font-size: var(--fs-sm); }
  .grouphead { display: flex; align-items: center; gap: 3px; min-width: 0; padding: 4px 6px; background: var(--bg-2); border-bottom: 1px solid var(--line-2); }
  .groupname { display: flex; align-items: center; gap: 5px; flex: 1; min-width: 0; background: none; border: 0; padding: 0; color: var(--fg-dim); text-align: left; font-size: var(--fs-sm); }
  .groupname:hover { color: var(--fg-hi); } .arrow { color: var(--fg-mute); } .groupcount { margin-left: auto; color: var(--fg-faint); font-size: 10px; }
  .groupadd { background: none; border: 0; color: var(--fg-mute); font-size: 15px; line-height: 1; } .groupadd:hover { color: var(--accent-hi); }
  .msel { display: flex; gap: 4px; margin-top: 4px; }
  .mgo { flex: 1; background: var(--accent-dim, var(--bg-3)); border: 1px solid var(--accent); color: var(--fg-hi); padding: 3px 6px; cursor: pointer; }
  .mgo:disabled { opacity: 0.5; cursor: default; }
  .mx, .mlink, .undo { background: none; border: 0; color: var(--fg-mute); font-size: var(--fs-sm); cursor: pointer; }
  .mlink { margin-top: 4px; padding: 0; } .mlink:hover, .mx:hover, .undo:hover { color: var(--fg); }
  .undo { border: 1px solid var(--line-2); padding: 0 4px; font-size: 10px; margin-left: auto; }
  .chats { width: 190px; flex: none; display: flex; flex-direction: column; min-height: 0; border: 1px solid var(--line); background: var(--panel-bg); }
  .head { padding: 6px; border-bottom: 1px solid var(--line); }
  .new { width: 100%; background: var(--bg-2); border: 1px solid var(--line-3); color: var(--fg-hi); padding: 4px 8px; cursor: pointer; display: flex; align-items: center; gap: 6px; justify-content: center; }
  .new:hover { border-color: var(--accent); color: var(--accent-hi); }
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
  .ci:hover .acts { display: inline-flex; }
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
