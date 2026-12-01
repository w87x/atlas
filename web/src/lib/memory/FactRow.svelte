<script>
  import { ago, stamp } from '../store.svelte.js';
  import Bar from '../ui/Bar.svelte';
  import Badge from '../ui/Badge.svelte';
  import Button from '../ui/Button.svelte';
  import Icon from '../ui/Icon.svelte';

  let { f, showbank, onopen, onpin, onsplit, ondelete } = $props();
  // rank colour: red lowest · orange low · yellow middling, or high but not trusted · green high and trusted · blue highest · violet set by hand
  const rankColor = (f) => f.tags?.includes('user-rank') ? '#b07cff' : f.rank >= 3 ? 'var(--accent)'
    : f.rank >= 1.5 ? (f.confidence >= 0.7 ? 'var(--ok)' : '#e6d84a')
    : f.rank >= 0.8 ? '#e6d84a' : f.rank >= 0.4 ? 'var(--attn)' : 'var(--err)';
  const rankName = (f) => f.tags?.includes('user-rank') ? 'set by you' : f.rank >= 3 ? 'highest' : f.rank >= 1.5 ? (f.confidence >= 0.7 ? 'high, trusted' : 'high, not fully trusted') : f.rank >= 0.8 ? 'middling' : f.rank >= 0.4 ? 'low' : 'lowest';
  // value_ratio: how durable/reusable a fact is likely to be (a standing attribute vs. a one-off event) —
  // distinct from rank (earned by usage) and confidence (how sure we are it's true).
  const valueColor = (v) => v >= 0.7 ? 'var(--fg)' : v >= 0.4 ? 'var(--warn)' : 'var(--attn)';
  const valueName = (v) => v >= 0.7 ? 'durable' : v >= 0.4 ? 'mixed' : 'transient';
</script>

<tr class="click" onclick={() => onopen(f)} class:old={f.valid_to} class:concl={f.kind === 'conclusion'}>
  <td data-sort={f.rank}><Bar value={Math.min(f.rank, 3)} max={3} color={rankColor(f)} height={4} label="rank {f.rank.toFixed(2)} — {rankName(f)}" />{#if f.kind !== 'conclusion'}<Bar value={f.value_ratio} max={1} color={valueColor(f.value_ratio)} height={3} label="value {Math.round(f.value_ratio * 100)}% — {valueName(f.value_ratio)} — how likely this is to still matter later, distinct from rank/confidence" />{/if}{#if f.score}<div class="sm mute">{f.score.toFixed(2)}</div>{/if}</td>
  <td class="pre">{#if f.pinned}<Icon name="pin" size={10} /> {/if}{f.text}{#if f.status === 'rejected'} <Badge tone="err" title="you said this is false; not learned again, and forgotten once nobody has brought it up for a month">rejected</Badge>{/if}{#if f.also_in?.length}<Badge tone="mute" title="also shown in {f.also_in.join(', ')}">+{f.also_in.length}</Badge>{/if}{#if f.valid_to}<Badge tone="mute" title="{f.status} {stamp(f.valid_to)}">{f.status === 'superseded' ? 'replaced' : f.status === 'expired' ? 'expired' : 'retired'}</Badge>{:else if f.status === 'contested'}<Badge tone="warn" title="a live fact contradicts this one — see Review">disputed</Badge>{:else if f.status === 'proposed'}<Badge tone="attn" title="proposed by an agent on probation — not used until you approve it (Review)">proposed</Badge>{/if}{#if f.confirmation === 'user_confirmed'}<Badge tone="ok" title="you vouched for this fact: trusted, and it is forgotten four times slower">confirmed</Badge>{:else if f.confirmation === 'multi_source_confirmed'}<Badge tone="ok" title="two or more independent sources agree">sources</Badge>{/if}{#if f.expires_at && !f.valid_to}<Badge tone="mute" title="a volatile fact: retired automatically after {stamp(f.expires_at)}">expires</Badge>{/if}{#if f.kind === 'conclusion'}<Badge tone="accent" title="a conclusion drawn from {f.proof} facts ({(f.confidence * 100).toFixed(0)}% sure)">{f.tags?.find((x) => ['pattern','deduction','hypothesis','trend','preference','risk','question'].includes(x)) || 'conclusion'} · {f.proof}</Badge>{#if f.stale}<Badge tone="warn" title="some of its evidence was retired; the next reflection revises it">review</Badge>{/if}{:else if f.confidence < 0.5}<Badge tone="attn" title="learned from untrusted content{f.origins?.length ? ' (' + f.origins.join(', ') + ')' : ''}">unverified</Badge>{:else if f.origins?.length > 1}<Badge tone="ok" title="the same fact was found on {f.origins.join(', ')}">{f.origins.length} sites</Badge>{/if}{#if f.via}<Badge tone="mute" title="not matched by the query itself: reached through a link from #{f.via}">via #{f.via}</Badge>{/if}</td>
  {#if showbank}<td class="dim nowrap">{f.bank}</td>{/if}
  <td class="mute sm">{(f.tags || []).join(', ')}</td>
  <td class="mute sm">{f.links || ''}</td>
  <td class="mute">{f.hits}</td>
  <td class="mute sm">{ago(f.created_at)}</td>
  <td class="nowrap">
    {#if f.kind !== 'conclusion'}<Button size="sm" variant={f.pinned ? 'accent' : 'ghost'} title={f.pinned ? 'unpin' : 'pin: never auto-archived or decayed'} onclick={(e) => onpin(f, e)}><Icon name="pin" size={11} /></Button>
    {#if !f.valid_to}<Button size="sm" variant="ghost" title="split into separate atomic facts, if this one bundles more than one claim" onclick={(e) => onsplit(f, e)}><Icon name="split" size={11} /></Button>{/if}{/if}
    <Button size="sm" variant="ghost" title="forget" onclick={(e) => ondelete(f, e)}><Icon name="trash" size={11} /></Button>
  </td>
</tr>

<style>
  tr.old td { opacity: 0.55; }
  tr.concl td:nth-child(2) { border-left: 2px solid var(--accent-dim); background: color-mix(in srgb, var(--accent-bg) 55%, transparent); }
</style>
