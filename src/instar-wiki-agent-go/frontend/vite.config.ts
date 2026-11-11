import {defineConfig} from 'vitest/config'
import react from '@vitejs/plugin-react'

// https://vitejs.dev/config/
export default defineConfig({
  plugins: [react()],
  // Component tests (plan step 21): jsdom + React Testing Library, driven by
  // `npm test` → `vitest run`. Mirrors the Rust track's setup 1:1.
  test: {
    environment: 'jsdom',
  },
})
