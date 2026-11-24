// A project bank groups its chats; Main stays at the top and unattached chats remain together.
export function groupChats(chats, projects) {
  const main = chats.filter((c) => !c.topic);
  const index = new Map(projects.map((p) => [p.id, p]));
  const groups = new Map();
  const ungrouped = [];
  for (const c of chats) {
    if (!c.topic) continue;
    if (!c.project_bank_id) { ungrouped.push(c); continue; }
    const id = c.project_bank_id;
    if (!groups.has(id)) { const p = index.get(id); groups.set(id, { id, name: p?.name || (c.project || '').replace(/^project:/, '') || 'Project', hidden: !!p?.hidden, canCreate: !p || (p.status === 'active' && !p.hidden), chats: [] }); }
    groups.get(id).chats.push(c);
  }
  return { main, groups: [...groups.values()].sort((a, b) => a.name.localeCompare(b.name)), ungrouped };
}
