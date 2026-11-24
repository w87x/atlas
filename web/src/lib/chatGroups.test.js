import test from 'node:test';
import assert from 'node:assert/strict';
import { groupChats } from './chatGroups.js';
test('groups assigned chats and keeps Main and unassigned separate', () => {
 const data = groupChats([{id:1,topic:''},{id:2,topic:'c2',project_bank_id:7,project:'project:Trip'},{id:3,topic:'c3'},{id:4,topic:'c4',project_bank_id:7}], [{id:7,name:'Trip',hidden:true},{id:8,name:'Old'}]);
 assert.deepEqual(data.main.map(c=>c.id),[1]);assert.deepEqual(data.groups.map(g=>[g.name,g.hidden,g.chats.length]),[['Trip',true,2]]);assert.deepEqual(data.ungrouped.map(c=>c.id),[3]);
});
