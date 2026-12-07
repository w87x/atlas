<script>
  // Colour theme selector, grouped by family: a family is a design language (texture, LEDs, background
  // art), a theme is a colour variant of it. One card per theme with a swatch strip; the choice applies at
  // once and is remembered on this device.
  import { FAMILIES, THEMES, TEXTURES, applyTheme, currentTheme, applyTexture, currentTexture } from '../themes.js';
  let cur = $state(currentTheme());
  const pick = (id) => { cur = applyTheme(id); };
  let tex = $state(currentTexture());
  const pickTex = (id) => { tex = applyTexture(id); };
</script>

{#each FAMILIES as f (f.id)}
  <div class="family">
    <h4>{f.name}<span class="fblurb"> — {f.blurb}</span></h4>
    <div class="themes" role="radiogroup" aria-label="{f.name} colour theme">
      {#each THEMES.filter((t) => t.family === f.id) as t (t.id)}
        <button type="button" role="radio" aria-checked={cur === t.id} class="card" class:on={cur === t.id} onclick={() => pick(t.id)}>
          <span class="sw">{#each t.swatch as c}<i style="background:{c}"></i>{/each}</span>
          <b>{t.name}</b>
          <span class="sm mute">{t.blurb}</span>
        </button>
      {/each}
    </div>
  </div>
{/each}
<div class="tex" role="radiogroup" aria-label="Background texture">
  <span class="sm mute">Background</span>
  {#each TEXTURES as x (x.id)}<button type="button" role="radio" aria-checked={tex === x.id} class="chip" class:on={tex === x.id} onclick={() => pickTex(x.id)} title={x.id === 'grid' ? 'the family pattern of the current theme' : 'no pattern'}>{x.name}</button>{/each}
</div>

<style>
  .family { margin-bottom: 10px; }
  .family h4 { margin: 0 0 5px; }
  .fblurb { text-transform: none; letter-spacing: normal; font-weight: 400; color: var(--fg-mute); }
  .themes { display: grid; grid-template-columns: repeat(auto-fill, minmax(190px, 1fr)); gap: 8px; }
  .card { display: flex; flex-direction: column; align-items: flex-start; gap: 5px; padding: 8px; text-align: left; background: var(--bg-2); border: 1px solid var(--line); color: var(--fg); }
  .card:hover { border-color: var(--line-3); }
  .card.on { border-color: var(--accent); box-shadow: var(--glow-accent); }
  .card b { color: var(--fg-hi); letter-spacing: 0.06em; text-transform: uppercase; font-size: var(--fs-sm); }
  .sw { display: flex; width: 100%; height: 14px; border: 1px solid var(--line-2); }
  .sw i { flex: 1; display: block; }
  .tex { display: flex; align-items: center; gap: 6px; margin-top: 8px; }
</style>
