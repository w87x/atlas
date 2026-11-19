import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import { writeFileSync } from 'node:fs';

// Dev: `npm run dev` proxies the WebSocket and artifact downloads to the Go backend.
const backend = process.env.ASSISTANT_BACKEND || '127.0.0.1:7777';

export default defineConfig({
  // emptyOutDir wipes dist/.gitkeep, which is what keeps the folder (and so go:embed) present in a fresh clone
  plugins: [svelte(), { name: 'keep-dist', closeBundle() { writeFileSync('dist/.gitkeep', ''); } }],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
    chunkSizeWarningLimit: 900,
    // one chunk per page folder: the boot loads many small parallel JS transfers instead of
    // one 600KB response — kinder to slow/wifi paths and to the browser cache on every deploy
    rollupOptions: {
      output: {
        manualChunks(id) {
          const m = id.match(/\/src\/pages\/([a-z0-9-]+)\.\w+$/i);
          return m ? `pg-${m[1]}` : undefined;
        },
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      // the backend only accepts its own origin, so present it as one (the dev page itself is on :5173)
      '/ws': { target: `ws://${backend}`, ws: true, changeOrigin: true, headers: { origin: `http://${backend}` } },
      '/artifacts': `http://${backend}`,
    },
  },
});
