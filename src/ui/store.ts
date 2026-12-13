export type StoreListener<T> = (state: T, prev: T) => void;

export interface Store<T> {
  get(): T;
  set(next: T): void;
  update(fn: (prev: T) => T): void;
  subscribe(listener: StoreListener<T>): () => void;
  /** Restores the store to a fresh copy of its initial state. */
  reset(): void;
}

function cloneInitialState<T>(value: T): T {
  if (typeof structuredClone === "function") {
    try {
      return structuredClone(value);
    } catch {
      return value;
    }
  }
  return value;
}

/**
 * Creates a lightweight reactive store module with synchronous equality check
 * and subscriber notification (F-03).
 */
export function createStore<T>(initial: T): Store<T> {
  const initialSnapshot = cloneInitialState(initial);
  let state = initial;
  const listeners = new Set<StoreListener<T>>();

  function get(): T {
    return state;
  }

  function set(next: T): void {
    if (Object.is(next, state)) return;
    const prev = state;
    state = next;
    for (const fn of [...listeners]) {
      fn(state, prev);
    }
  }

  function update(fn: (prev: T) => T): void {
    set(fn(state));
  }

  function subscribe(listener: StoreListener<T>): () => void {
    listeners.add(listener);
    return () => {
      listeners.delete(listener);
    };
  }

  function reset(): void {
    set(cloneInitialState(initialSnapshot));
  }

  return { get, set, update, subscribe, reset };
}

/**
 * Coalesces rapid state changes into a single microtask render pass.
 */
export function createRenderScheduler(renderFn: () => void): {
  schedule(): void;
  flush(): void;
  dispose(): void;
} {
  let queued = false;
  let disposed = false;

  function flush(): void {
    if (disposed || !queued) return;
    queued = false;
    renderFn();
  }

  function schedule(): void {
    if (disposed || queued) return;
    queued = true;
    queueMicrotask(flush);
  }

  function dispose(): void {
    disposed = true;
    queued = false;
  }

  return { schedule, flush, dispose };
}
