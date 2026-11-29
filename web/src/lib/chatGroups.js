// Projects group conversations without changing their memory; empty projects stay out of
// the way unless requested, and the most recently active groups appear first.
export function groupChats(chats, projects, options = {}) {
  const query = String(options.search || '').trim().toLocaleLowerCase();
  const index = new Map(projects.map((p) => [p.id, p]));
  const main = [], groups = new Map(), ungrouped = [];
  const matches = (s) => String(s || '').toLocaleLowerCase().includes(query);
  for (const c of chats) {
    const p = index.get(c.project_bank_id);
    if (query && !matches(c.title || (!c.topic ? 'Main' : 'New chat')) && !matches(p?.name || c.project)) continue;
    if (!c.topic) { main.push(c); continue; }
    if (!c.project_bank_id) { ungrouped.push(c); continue; }
    const id = c.project_bank_id;
    if (!groups.has(id)) groups.set(id, { id, name: p?.name || (c.project || '').replace(/^project:/, '') || 'Project', hidden: !!p?.hidden, canCreate: !p || (p.status === 'active' && !p.hidden), chats: [] });
    groups.get(id).chats.push(c);
  }
  if (options.includeEmpty) for (const p of projects) {
    if (p.hidden || p.status !== 'active' || groups.has(p.id) || (query && !matches(p.name))) continue;
    groups.set(p.id, { id: p.id, name: p.name, hidden: false, canCreate: true, chats: [] });
  }
  const recent = (g) => Math.max(0, ...g.chats.map((c) => Date.parse(c.last_at) || 0));
  return { main, groups: [...groups.values()].sort((a, b) => recent(b) - recent(a) || a.name.localeCompare(b.name)), ungrouped };
}
