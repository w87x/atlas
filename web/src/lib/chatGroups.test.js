import test from 'node:test';
import assert from 'node:assert/strict';
import { groupChats } from './chatGroups.js';
test('groups assigned chats and keeps Main and unassigned separate', () => {
 const data = groupChats([{id:1,topic:''},{id:2,topic:'c2',project_bank_id:7,project:'project:Trip'},{id:3,topic:'c3'},{id:4,topic:'c4',project_bank_id:7}], [{id:7,name:'Trip',hidden:true},{id:8,name:'Old'}]);
 assert.deepEqual(data.main.map(c=>c.id),[1]);assert.deepEqual(data.groups.map(g=>[g.name,g.hidden,g.chats.length]),[['Trip',true,2]]);assert.deepEqual(data.ungrouped.map(c=>c.id),[3]);
});
test('searches names and projects, sorts by recent activity, and can show empty projects', () => {
 const chats = [{id:1,topic:'',title:'Main'},{id:2,topic:'c2',title:'Photos',project_bank_id:7,last_at:'2026-01-01'},{id:3,topic:'c3',title:'Home',project_bank_id:8,last_at:'2026-02-01'},{id:4,topic:'c4',title:'No project'}];
 const projects = [{id:7,name:'Trip',status:'active'}, {id:8,name:'House',status:'active'}, {id:9,name:'Camera',status:'active'}, {id:10,name:'Hidden',status:'active',hidden:true}];
 assert.deepEqual(groupChats(chats,projects).groups.map(g=>g.name),['House','Trip']);
 assert.deepEqual(groupChats(chats,projects,{search:'trip'}).groups[0].chats.map(c=>c.id),[2]);
 assert.deepEqual(groupChats(chats,projects,{search:'no project'}).ungrouped.map(c=>c.id),[4]);
 assert.deepEqual(groupChats(chats,projects,{includeEmpty:true,search:'camera'}).groups.map(g=>g.name),['Camera']);
 assert.equal(groupChats(chats,projects,{includeEmpty:true}).groups.some(g=>g.name==='Hidden'),false);
});

test('shows Main first and all other chats by recency across projects', async () => {
 const { chatRows } = await import('./chatGroups.js');
 const chats = [{id:1,topic:'',title:'Main'}, {id:2,topic:'c2',title:'Old',project_bank_id:7,last_at:'2026-01-01'}, {id:3,topic:'c3',title:'New',last_at:'2026-03-01'}, {id:4,topic:'c4',title:'Middle',project_bank_id:8,last_at:'2026-02-01'}];
 const projects = [{id:7,name:'Trip'}, {id:8,name:'Home'}];
 assert.deepEqual(chatRows(chats,projects).map(c=>c.id),[1,3,4,2]);
 assert.deepEqual(chatRows(chats,projects,'trip').map(c=>c.id),[2]);
 assert.deepEqual(chatRows(chats,projects,'main').map(c=>c.id),[1]);
 assert.deepEqual(chatRows(chats,projects,'missing'),[]);
});
