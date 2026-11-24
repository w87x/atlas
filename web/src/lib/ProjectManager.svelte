<script>
  import { S, call, confirmBox, go, loadProjects, newChat, toast } from './store.svelte.js';
  import { tick } from 'svelte';
  import Modal from './ui/Modal.svelte';
  import Button from './ui/Button.svelte';
  import Input from './ui/Input.svelte';
  let { open = $bindable(false) } = $props();
  let draft = $state('');
  let editing = $state(0);
  let rename = $state('');
  let renameInput = $state();
  let busy = $state(false);
  let search = $state('');
  const rows = $derived(S.projects.filter((p) => p.name.toLowerCase().includes(search.trim().toLowerCase())));
  const unused = $derived(S.projects.filter((p) => !p.hidden && !p.active_chats && !p.archived_chats).length);
  $effect(() => { if (open) loadProjects(); });
  async function create() {
    const name = draft.trim(); if (!name || busy) return;
    busy = true; const id = await call('projects.create', { name }); busy = false;
    if (id) { draft = ''; await loadProjects(); toast(`Project “${name}” created`); }
  }
  async function editName(p) { editing = p.id; rename = p.name; await tick(); renameInput?.focus(); renameInput?.select(); }
  async function startChat(p) { if (await newChat('', p.id)) open = false; }
  async function saveName(p) {
    const name = rename.trim(); editing = 0; if (!name || name === p.name) return;
    if (await call('projects.rename', { id: p.id, name })) await loadProjects();
  }
  async function visibility(p) {
    if (await call('projects.visibility', { id: p.id, hidden: !p.hidden })) { await loadProjects(); toast(p.hidden ? 'Project shown in chat' : 'Project hidden from chat'); }
  }
  async function hideUnused() {
    const n = await call('projects.hide_unused');
    if (n !== undefined) { await loadProjects(); toast(`Hidden ${n} project${n === 1 ? '' : 's'} without chats`); }
  }
  function memories(p) { open = false; S.memoryBank = p.id; go('memory'); }
  async function remove(p) {
    const text = `Permanently delete “${p.name}”? This deletes ${p.all_facts} stored fact(s), including history, and related project memory. It unassigns ${p.active_chats + p.archived_chats} chat(s); ${p.shared_facts} shared-fact link(s) are removed. Chats stay, but saved prompts may still refer to this project. This cannot be undone.`;
    if (!(await confirmBox({ title: 'Delete project and memory', text, ok: 'Delete project', danger: true }))) return;
    if (await call('projects.delete', { id: p.id })) { await loadProjects(); toast('Project and its memory deleted'); }
  }
</script>

<Modal bind:open title="Manage projects" width={760}>
  <div class="intro">Projects group chats and focus their memory. Hiding a project only removes it from the chat picker; its memories remain available. Projects with chats stay visible in the chat list. Renaming a project changes its memory-bank name; saved prompts may still use the old name.</div>
  <div class="create"><Input bind:value={draft} placeholder="New project name" onenter={create} /><Button size="sm" variant="primary" disabled={!draft.trim() || busy} onclick={create}>Create</Button></div>
  <div class="toolbar"><Input bind:value={search} placeholder="Filter projects" /><Button size="sm" disabled={!unused} onclick={hideUnused} title="Hide projects with no active or archived chats. Memory stays intact.">Hide unused ({unused})</Button></div>
  <div class="projects">
    {#each rows as p (p.id)}
      <div class="project">
        <div class="line">
          {#if editing === p.id}<input class="rename" bind:this={renameInput} bind:value={rename} onblur={() => saveName(p)} onkeydown={(e) => { if (e.key === 'Enter') saveName(p); if (e.key === 'Escape') editing = 0; }} aria-label="Project name" />
          {:else}<button type="button" class="name" title="Rename project" onclick={() => editName(p)}>{p.name}</button>{/if}
          {#if p.hidden}<span class="badge">hidden from chat</span>{/if}
          {#if p.status !== 'active'}<span class="badge">memory {p.status}</span>{/if}
          <span class="grow"></span>
        </div>
        <div class="meta">{p.active_chats} active · {p.archived_chats} archived chat{p.active_chats + p.archived_chats === 1 ? '' : 's'} · {p.facts} current / {p.all_facts} total facts{#if p.shared_facts} · {p.shared_facts} shared{/if}</div>
        {#if p.description}<div class="desc">{p.description}</div>{/if}
        <div class="actions">{#if !p.hidden && p.status === 'active'}<button type="button" onclick={() => startChat(p)}>New chat</button>{/if}<button type="button" onclick={() => memories(p)}>View memory</button><button type="button" onclick={() => visibility(p)}>{p.hidden ? 'Show in chat' : 'Hide from chat'}</button><button type="button" class="danger" onclick={() => remove(p)}>Delete…</button></div>
      </div>
    {:else}<div class="empty">No matching projects.</div>{/each}
  </div>
</Modal>

<style>
  .intro { color: var(--fg-dim); font-size: var(--fs-sm); line-height: 1.5; }
  .create, .toolbar { display: flex; gap: 6px; align-items: center; } .create :global(input), .toolbar :global(input) { flex: 1; min-width: 0; }
  .projects { border: 1px solid var(--line); }
  .project { padding: 8px 10px; border-bottom: 1px solid var(--line); } .project:last-child { border-bottom: 0; }
  .line, .actions { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
  .name { background: none; border: 0; padding: 0; color: var(--fg-hi); font: inherit; font-weight: 700; text-align: left; overflow-wrap: anywhere; } .name:hover { text-decoration: underline; }
  .rename { background: var(--bg); color: var(--fg); border: 1px solid var(--accent); font: inherit; min-width: 0; }
  .badge { font-size: 10px; color: var(--fg-mute); border: 1px solid var(--line-3); padding: 1px 4px; }
  .meta, .desc { color: var(--fg-mute); font-size: var(--fs-sm); margin-top: 3px; overflow-wrap: anywhere; } .desc { color: var(--fg-dim); }
  .actions { margin-top: 5px; } .actions button { background: none; border: 0; padding: 0; color: var(--accent-hi); font-size: var(--fs-sm); } .actions button:hover { text-decoration: underline; } .actions .danger { color: var(--err); }
  .empty { padding: 12px; color: var(--fg-mute); }
  @media (max-width: 600px) { .toolbar { flex-wrap: wrap; } .toolbar :global(input) { min-width: 100%; } }
</style>
