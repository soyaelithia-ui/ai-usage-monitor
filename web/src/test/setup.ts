// Vitest setup: Node 25/26 exposes a native `localStorage` global getter that
// resolves to undefined unless the process runs with --localstorage-file,
// which shadows jsdom's implementation. Provide a minimal in-memory fallback
// so tests keep working on every supported Node version.
function ensureLocalStorage(): void {
  if (typeof globalThis.localStorage !== 'undefined') return;

  const store = new Map<string, string>();
  const fallback: Storage = {
    get length() {
      return store.size;
    },
    clear: () => {
      store.clear();
    },
    getItem: (key: string) => store.get(key) ?? null,
    key: (index: number) => Array.from(store.keys())[index] ?? null,
    removeItem: (key: string) => {
      store.delete(key);
    },
    setItem: (key: string, value: string) => {
      store.set(key, String(value));
    },
  };

  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    value: fallback,
  });
}

ensureLocalStorage();
