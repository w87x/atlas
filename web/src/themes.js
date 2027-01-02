import { paintTexture } from './textures.js';

// Colour themes. The tokens live in app.css (default "emerald") and themes.css; this picks one, remembers it
// on this device, and applies it before the app mounts so there is no flash of the default colours.
//
// A theme belongs to a family, and the family owns the design language — the texture pattern, the LED
// behaviour, the shape of the background art — while the theme itself is a colour variant of that language.
// Minerals is the original: glass panels, a plain grid, round LEDs that swell softly. Avionics is a jet
// fighter at night: HUD symbology in the glass, a graticule, square annunciator lamps that blink hard.

export const FAMILIES = [
  { id: 'mineral', name: 'Minerals', blurb: 'gemstones and stone — the original language' },
  { id: 'avionics', name: 'Avionics', blurb: 'jet fighter glass: HUD symbology, annunciator lamps, cockpit night' },
  { id: 'electronics', name: 'Electronics', blurb: 'workbench parts: tubes glowing in glass, solder, dark panels' },
];

export const THEMES = [
  { id: 'emerald', family: 'mineral', name: 'Emerald', blurb: 'mint on black — the original', swatch: ['#030806', '#3ee8a6', '#4499ee', '#ff9900'] },
  { id: 'tanzanite', family: 'mineral', name: 'Tanzanite', blurb: 'blue-violet gemstone, a galaxy in a pocket', swatch: ['#04021a', '#a99bff', '#4fb4ff', '#ff48c8'] },
  { id: 'cobaltite', family: 'mineral', name: 'Cobaltite', blurb: 'blue and silver, orange accent', swatch: ['#030914', '#c4d2e6', '#26518f', '#ff8a1f'] },
  { id: 'amber', family: 'mineral', name: 'Amber', blurb: 'honey resin with a warm glow', swatch: ['#0d0702', '#ffb347', '#a8661f', '#5eb8ff'] },
  { id: 'amethyst', family: 'mineral', name: 'Amethyst', blurb: 'lilac crystal, magenta depth', swatch: ['#0b0414', '#d3a6ff', '#7c3dd6', '#5ee0c8'] },
  { id: 'opal', family: 'mineral', name: 'Opal', blurb: 'pale stone, slowly moving flashes of colour', swatch: ['#060a11', '#bfe9ee', '#4a7d97', '#ff9ee0'] },
  { id: 'aquamarine', family: 'mineral', name: 'Aquamarine', blurb: 'clear sea-water, light drifting through it', swatch: ['#021416', '#7fe8f2', '#1c6b70', '#7aa8ff'] },
  { id: 'moonstone', family: 'mineral', name: 'Moonstone', blurb: 'milky blue-white with a slow floating sheen', swatch: ['#090c14', '#d6def5', '#5a6b96', '#8fa8ff'] },
  { id: 'obsidian', family: 'mineral', name: 'Obsidian', blurb: 'volcanic glass: neutral greys, cool cyan', swatch: ['#060606', '#d4d4d8', '#5b5e66', '#44d9e6'] },
  { id: 'hud', family: 'avionics', name: 'HUD', blurb: 'phosphor green symbology on cockpit glass', swatch: ['#020606', '#3dff8f', '#ffb347', '#ff5a4d'] },
  { id: 'radar', family: 'avionics', name: 'Radar', blurb: 'PPI scope: range rings, a slow sweep, blips with tails on night glass', swatch: ['#020705', '#55ff9a', '#ffc14d', '#ff6a4d'] },
  { id: 'mfd', family: 'avionics', name: 'MFD', blurb: 'two-tone amber display: course line, contour rings, waypoints', swatch: ['#0a0500', '#ffb000', '#ffc24d', '#ff5a3d'] },
  { id: 'nvg', family: 'avionics', name: 'NVG', blurb: 'night vision: blue-green phosphor through grain, a bright centre', swatch: ['#04080a', '#96ffb8', '#8fd4ff', '#ff7a5c'] },
  { id: 'nixie', family: 'electronics', name: 'Nixie', blurb: 'neon digits glowing in glass tubes on a dark faceplate', swatch: ['#0a0605', '#ff8f3f', '#57e0a8', '#ff6a52'] },
  { id: 'copper', family: 'electronics', name: 'Copper', blurb: 'bare board: solder-mask green, copper traces, silkscreen white', swatch: ['#071009', '#dba57c', '#dde6dd', '#ff5a4d'] },
  { id: 'valve', family: 'electronics', name: 'Valve', blurb: 'violet glass over an amber filament, warm and glowing', swatch: ['#0b0608', '#c99bf2', '#ffb054', '#ff5a4d'] },
  { id: 'crt', family: 'electronics', name: 'CRT', blurb: 'P1 green monitor: scanlines, bloom, pixel headings', swatch: ['#030805', '#45ff7d', '#9dffc4', '#ffb347'] },
  { id: 'led', family: 'electronics', name: 'LED', blurb: 'red segments on black — an alarm clock at three in the morning', swatch: ['#070302', '#ff4433', '#45e07c', '#ffb347'] },
  { id: 'carbon', family: 'electronics', name: 'Carbon', blurb: 'resistor body: kraft, colour bands, a gold tolerance ring', swatch: ['#16100a', '#e3c9a2', '#e8b34d', '#ff5a4d'] },
];
// names used by earlier versions
const LEGACY = { terminal: 'emerald', cobalt: 'cobaltite' };
const KEY = 'assistant.theme';

// The family a theme id belongs to; unknown ids fall back to the original language.
export function familyOf(id) {
  const t = THEMES.find((x) => x.id === id);
  return t ? t.family : 'mineral';
}

export function currentTheme() {
  try { let t = JSON.parse(localStorage.getItem(KEY)); t = LEGACY[t] || t; if (THEMES.some((x) => x.id === t)) return t; } catch {}
  return 'emerald';
}

export function applyTheme(id, save = true) {
  id = LEGACY[id] || id;
  if (!THEMES.some((x) => x.id === id)) id = 'emerald';
  const root = document.documentElement;
  root.dataset.family = familyOf(id); // the design language: texture, LEDs, background art style
  if (id === 'emerald') delete root.dataset.theme; else root.dataset.theme = id; // Emerald is the base tokens in app.css
  // the browser chrome (iOS status bar, tab strip) follows the page background
  const bg = getComputedStyle(root).getPropertyValue('--bg').trim();
  if (bg) document.querySelector('meta[name="theme-color"]')?.setAttribute('content', bg);
  if (save) { try { localStorage.setItem(KEY, JSON.stringify(id)); } catch {} }
  paintTexture(id);
  window.dispatchEvent(new CustomEvent('assistant-theme', { detail: id }));
  return id;
}

// Texture: the family pattern (the graticule for Avionics, the plain grid otherwise) over a subtle colour
// wash (the default), or "none". Remembered per device.
export const TEXTURES = [{ id: 'grid', name: 'Grid' }, { id: 'none', name: 'None' }];
const TKEY = 'assistant.texture';
const LEGACY_TEXTURE = { mineral: 'grid' }; // name used by earlier versions

export function currentTexture() {
  try { let t = JSON.parse(localStorage.getItem(TKEY)); t = LEGACY_TEXTURE[t] || t; if (TEXTURES.some((x) => x.id === t)) return t; } catch {}
  return 'grid';
}

export function applyTexture(id, save = true) {
  id = LEGACY_TEXTURE[id] || id;
  if (!TEXTURES.some((x) => x.id === id)) id = 'grid';
  const root = document.documentElement;
  root.dataset.texture = id;
  if (save) { try { localStorage.setItem(TKEY, JSON.stringify(id)); } catch {} }
  paintTexture(currentTheme(), id);
  return id;
}
