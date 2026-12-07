import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

export default defineConfig({
  plugins: [react()],
  build: {
    outDir: 'dist',
    // No JS lowering: esbuild's `||=` lowering miscompiled xterm.js's
    // `requestMode` (evanw/esbuild#4297). Vite 8's Oxc output is correct.
    target: 'esnext',
    // Keep `min-width` media queries; range syntax needs Safari 16.4.
    cssTarget: 'safari15',
  },
})
