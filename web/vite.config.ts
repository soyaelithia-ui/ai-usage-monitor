import { defineConfig, type Plugin } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';

// web/dist/.gitkeep is tracked so `//go:embed all:dist` always has a directory
// to embed, even on a fresh checkout. emptyOutDir wipes it on every build, so
// re-emit the placeholder as part of the bundle.
function preserveDistGitkeep(): Plugin {
  return {
    name: 'preserve-dist-gitkeep',
    generateBundle() {
      this.emitFile({ type: 'asset', fileName: '.gitkeep', source: '' });
    },
  };
}

export default defineConfig({
  plugins: [svelte(), preserveDistGitkeep()],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
  },
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: ['src/test/setup.ts'],
    include: ['src/**/*.test.ts'],
  },
});
