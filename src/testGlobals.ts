/**
 * Test-only helpers for patching global or object properties without leaving
 * non-writable or stray `undefined` own properties behind across test files.
 */

interface SavedDescriptor {
  key: PropertyKey;
  desc: PropertyDescriptor | undefined;
}

function restoreSavedDescriptors(target: object, saved: SavedDescriptor[]): void {
  for (let i = saved.length - 1; i >= 0; i -= 1) {
    const entry = saved[i]!;
    if (entry.desc !== undefined) {
      Object.defineProperty(target, entry.key, entry.desc);
    } else {
      delete (target as Record<PropertyKey, unknown>)[entry.key];
    }
  }
}

/**
 * Captures the current own property descriptors for `keys` on `target` and
 * returns an idempotent `restore()` function that puts them back exactly as
 * they were (deleting keys that were not originally defined).
 */
export function saveProperties(target: object, keys: readonly PropertyKey[]): () => void {
  const saved: SavedDescriptor[] = keys.map((key) => ({
    key,
    desc: Object.getOwnPropertyDescriptor(target, key),
  }));
  let restored = false;
  return () => {
    if (restored) return;
    restored = true;
    restoreSavedDescriptors(target, saved);
  };
}

/**
 * Defines writable, enumerable, configurable test values for `patches` on
 * `target` and returns an idempotent `restore()` function that restores the
 * original property descriptors (or deletes newly created properties).
 */
export function patchProperties(target: object, patches: Record<PropertyKey, unknown>): () => void {
  const keys = Reflect.ownKeys(patches);
  const saved: SavedDescriptor[] = [];
  for (const key of keys) {
    saved.push({
      key,
      desc: Object.getOwnPropertyDescriptor(target, key),
    });
    Object.defineProperty(target, key, {
      value: patches[key],
      writable: true,
      enumerable: true,
      configurable: true,
    });
  }
  let restored = false;
  return () => {
    if (restored) return;
    restored = true;
    restoreSavedDescriptors(target, saved);
  };
}
