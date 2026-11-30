// Background texture: the plain grid. Nothing is pre-drawn — it is a small inline SVG (fine white lines) set on
// --tex and used by themes.css as a mask over a wash whose colour drifts between the theme's own colours, so the
// grid is never one flat colour. The 'none' mode simply clears the pattern.
import { currentTheme } from './themes.js';

function svgUrl(svg) {
  return `url("data:image/svg+xml;utf8,${svg.replace(/#/g, '%23').replace(/</g, '%3C').replace(/>/g, '%3E')}")`;
}

function grid() {
  const s = 19, n = 12, W = s * n;
  let d = '';
  for (let i = 0; i < n; i++) d += `M${i * s},0V${W}M0,${i * s}H${W}`;
  return { url: svgUrl(`<svg xmlns='http://www.w3.org/2000/svg' width='${W}' height='${W}'><path d='${d}' stroke='white' stroke-width='0.5' fill='none'/></svg>`), size: `${W}px ${W}px` };
}

// Point --tex / --tex-size at the grid, or clear them for 'none'. Called by applyTheme/applyTexture; the grid is
// theme-independent, so `theme` is kept only for the call sites' signature.
export function paintTexture(theme = currentTheme(), mode = document.documentElement.dataset.texture || 'grid') {
  const root = document.documentElement;
  if (mode === 'none') {
    root.style.removeProperty('--tex');
    root.style.removeProperty('--tex-size');
    root.style.removeProperty('--tex-repeat');
    return;
  }
  const t = grid();
  root.style.setProperty('--tex', t.url);
  root.style.setProperty('--tex-size', t.size);
  root.style.setProperty('--tex-repeat', 'repeat');
}
