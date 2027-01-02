import { mount } from 'svelte';
import '@fontsource/jetbrains-mono/400.css';
import '@fontsource/jetbrains-mono/500.css';
import '@fontsource/jetbrains-mono/700.css';
import '@fontsource/vt323/400.css'; // the CRT theme's pixel headings
import '@fontsource/saira-stencil-one/400.css'; // the NVG theme's stencil headings
import './app.css';
import './themes.css';
import { applyTheme, currentTheme, applyTexture, currentTexture } from './themes.js';
import App from './App.svelte';
import { installTableSort } from './lib/tablesort.js';

applyTheme(currentTheme(), false); // before mount: no flash of the default colours
applyTexture(currentTexture(), false);
installTableSort();
mount(App, { target: document.getElementById('app') });
