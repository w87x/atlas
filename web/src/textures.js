// Background texture. Nothing is pre-drawn — each family brings a small inline SVG pattern set on --tex
// and used by themes.css as a mask over a wash whose colour drifts between the theme own colours, so the
// pattern is never one flat colour. Minerals gets the plain grid; Avionics gets a graticule: fine minor
// lines with brighter majors every fourth, the graduation plate of a HUD. The 'none' mode clears it.
import { currentTheme, familyOf } from './themes.js';

function svgUrl(svg) {
  return `url("data:image/svg+xml;utf8,${svg.replace(/#/g, '%23').replace(/</g, '%3C').replace(/>/g, '%3E')}")`;
}

function grid() {
  const s = 19, n = 12, W = s * n;
  let d = '';
  for (let i = 0; i < n; i++) d += `M${i * s},0V${W}M0,${i * s}H${W}`;
  return { url: svgUrl(`<svg xmlns='http://www.w3.org/2000/svg' width='${W}' height='${W}'><path d='${d}' stroke='white' stroke-width='0.5' fill='none'/></svg>`), size: `${W}px ${W}px` };
}

// the Avionics pattern: minor lines every cell, majors every fourth — the same tile size as the grid,
// so switching family never moves the page rhythm, only its character

// Point --tex / --tex-size at the family pattern, or clear them for 'none'. Called by applyTheme/applyTexture.
export function paintTexture(theme = currentTheme(), mode = document.documentElement.dataset.texture || 'grid') {
  const root = document.documentElement;
  if (mode === 'none') {
    root.style.removeProperty('--tex');
    root.style.removeProperty('--tex-size');
    root.style.removeProperty('--tex-repeat');
    return;
  }
  const t = familyPattern(familyOf(theme));
  root.style.setProperty('--tex', t.url);
  root.style.setProperty('--tex-size', t.size);
  root.style.setProperty('--tex-repeat', 'repeat');
}

// the Avionics pattern: minor lines every cell, majors every fourth — the same tile size as the grid,
// so switching family never moves the page rhythm, only its character
function graticule() {
  const s = 19, n = 12, W = s * n;
  let minor = '', major = '';
  for (let i = 0; i < n; i++) {
    const p = i * s;
    if (i % 4 === 0) major += `M${p},0V${W}M0,${p}H${W}`;
    else minor += `M${p},0V${W}M0,${p}H${W}`;
  }
  return { url: svgUrl(`<svg xmlns='http://www.w3.org/2000/svg' width='${W}' height='${W}'><path d='${minor}' stroke='white' stroke-width='0.5' opacity='0.45' fill='none'/><path d='${major}' stroke='white' stroke-width='0.9' opacity='0.9' fill='none'/></svg>`), size: `${W}px ${W}px` };
}

// the Electronics pattern: perfboard — a dot at every hole, the prototype
// board every circuit starts on. Same tile size as the grid and graticule.
function perfboard() {
  const s = 19, n = 12, W = s * n;
  let c = '';
  for (let y = 0; y < n; y++) for (let x = 0; x < n; x++) c += `<circle cx='${x * s + s / 2}' cy='${y * s + s / 2}' r='0.8'/>`;
  return { url: svgUrl(`<svg xmlns='http://www.w3.org/2000/svg' width='${W}' height='${W}' fill='white' opacity='0.85'>${c}</svg>`), size: `${W}px ${W}px` };
}

// A family brings its own pattern; the minerals grid is the default every family falls back to.
function familyPattern(family) {
  if (family === 'avionics') return graticule();
  if (family === 'electronics') return perfboard();
  return grid();
}
