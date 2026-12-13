/**
 * Generation counter and lifecycle registries for the library and active routes.
 * Loaders capture the library epoch before a request and drop stale responses if
 * a library switch bumped it meanwhile; feature modules self-register library-scoped
 * and route-leave resets here instead of maintaining a centralized list in `main.ts`.
 */
let libraryScopeEpoch = 0;

export type LibraryScopedResetFn = () => void | Promise<void>;
export type RouteLeaveResetFn = () => void;

const libraryScopedResets = new Set<LibraryScopedResetFn>();
const routeLeaveResets = new Map<string, Set<RouteLeaveResetFn>>();

export function currentLibraryScope(): number {
  return libraryScopeEpoch;
}

export function bumpLibraryScope(): number {
  return ++libraryScopeEpoch;
}

/** Registers a reset handler invoked whenever the active library switches. */
export function registerLibraryScopedReset(fn: LibraryScopedResetFn): () => void {
  libraryScopedResets.add(fn);
  return () => {
    libraryScopedResets.delete(fn);
  };
}

/** Runs every registered library-scoped reset handler (awaiting async ones). */
export async function runLibraryScopedResets(): Promise<void> {
  for (const fn of Array.from(libraryScopedResets)) {
    await fn();
  }
}

/** Registers a cleanup callback invoked when leaving `routeName` (or changing its section). */
export function registerRouteLeaveReset(routeName: string, fn: RouteLeaveResetFn): () => void {
  let set = routeLeaveResets.get(routeName);
  if (!set) {
    set = new Set<RouteLeaveResetFn>();
    routeLeaveResets.set(routeName, set);
  }
  set.add(fn);
  return () => {
    set?.delete(fn);
    if (set && set.size === 0) {
      routeLeaveResets.delete(routeName);
    }
  };
}

/** Runs every reset callback registered for `routeName`. */
export function runRouteLeaveResets(routeName: string): void {
  const set = routeLeaveResets.get(routeName);
  if (!set) return;
  for (const fn of Array.from(set)) {
    fn();
  }
}
