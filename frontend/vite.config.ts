import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import path from 'path';
import fs from 'fs';
import crypto from 'crypto';

function getFaviconHash(): string {
  try {
    const buf = fs.readFileSync(path.resolve(__dirname, 'public/favicon.svg'));
    return crypto.createHash('sha256').update(buf).digest('hex').slice(0, 8);
  } catch {
    return 'dev';
  }
}

const faviconHash = getFaviconHash();

export default defineConfig({
  plugins: [
    react(),
    {
      name: 'favicon-cache-bust',
      transformIndexHtml(html) {
        return html.replace(/href="\/favicon\.svg(?:\?[^"]*)?"/, `href="/favicon.svg?v=${faviconHash}"`);
      },
    },
  ],
  define: {
    __GT_ALLOWED_PARENT_ORIGINS__: JSON.stringify(process.env.VITE_ALLOWED_PARENT_ORIGINS || ''),
    __GT_FAVICON_HASH__: JSON.stringify(faviconHash),
  },
  base: '/',
  build: {
    outDir: path.resolve(__dirname, '../dist/frontend'),
    emptyOutDir: true,
    chunkSizeWarningLimit: 1000,
    rollupOptions: {
      output: {
        manualChunks(id) {
          if (id.includes('node_modules')) {
            if (id.includes('react') || id.includes('react-dom')) {
              return 'vendor-react';
            }
            if (id.includes('@xterm')) {
              return 'vendor-xterm';
            }
            if (id.includes('@monaco-editor')) {
              return 'vendor-monaco';
            }
            if (id.includes('lucide-react')) {
              return 'vendor-lucide';
            }
            return 'vendor-others';
          }
        }
      }
    }
  },
  server: {
    host: '0.0.0.0',
    port: 5174,
    proxy: {
      '/api/terminal': {
        target: 'http://localhost:8000',
        ws: true
      }
    }
  }
});
