import { fileURLToPath, URL } from 'node:url'
import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import tailwindcss from '@tailwindcss/vite'

// API backend port — override with: VITE_API_PORT=3000 npm run dev
const apiPort = process.env.VITE_API_PORT ?? '8080'

// Subpath the built app is mounted under (e.g. nginx serving it at
// gio.epm.com.co/ui/roc/ alongside GIO's own routes). Affects only the
// built JS/CSS/router base — api/client.ts always fetches /dataservice/*
// as a root-absolute path, since that's GIO's own route, not ours, and
// must resolve to the site root regardless of where the app itself lives.
// Override at build time: VITE_BASE_PATH=/ui/roc/ npm run build
// (Vue Router already reads this back via import.meta.env.BASE_URL — see
// src/router/index.ts — no router code changes needed when this changes.)
const basePath = process.env.VITE_BASE_PATH ?? '/'

export default defineConfig({
  base: basePath,
  plugins: [vue(), tailwindcss()],
  resolve: {
    alias: {
      '@': fileURLToPath(new URL('./src', import.meta.url)),
    },
  },
  server: {
    proxy: {
      '/api': {
        target: `http://localhost:${apiPort}`,
        changeOrigin: true,
      },
      // GIO-compatible adapter (sa/1000, sa/1001) — the dashboard's actual
      // data source, see src/api/client.ts.
      '/dataservice': {
        target: `http://localhost:${apiPort}`,
        changeOrigin: true,
      },
    },
  },
})
