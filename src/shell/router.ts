import type { Locator } from "../api/locator";

export type SettingsSection =
  | "general"
  | "language"
  | "privacy"
  | "parsers"
  | "storage"
  | "sync"
  | "mcp"
  | "remote"
  | "secrets";

export type AppRoute =
  | { name: "library" }
  | { name: "subscriptions"; subscriptionId?: string }
  | { name: "graph"; paperId?: string }
  | { name: "discover" }
  | { name: "reader"; paperId: string; attachmentId?: string; page?: number; locator?: Locator }
  | { name: "jobs" }
  | { name: "quick-paste" }
  | { name: "settings"; section: SettingsSection }
  | { name: "ui-gallery" };

const VALID_SETTINGS_SECTIONS = new Set<SettingsSection>([
  "general",
  "language",
  "privacy",
  "parsers",
  "storage",
  "sync",
  "mcp",
  "remote",
  "secrets",
]);

export function normalizeSettingsSection(raw?: string | null): SettingsSection {
  const candidate = (raw ?? "").trim() as SettingsSection;
  if (!VALID_SETTINGS_SECTIONS.has(candidate)) {
    return "general";
  }
  return candidate;
}

function safeDecodeURIComponent(raw: string): string {
  try {
    return decodeURIComponent(raw);
  } catch {
    return raw;
  }
}

function sanitizeLocatorRects(raw: unknown): number[][] | undefined {
  if (!Array.isArray(raw)) return undefined;
  const valid = raw.filter(
    (r): r is number[] =>
      Array.isArray(r) &&
      r.length >= 4 &&
      r.every((n) => typeof n === "number" && Number.isFinite(n)),
  );
  return valid.length > 0 ? valid : undefined;
}

export function parseRoute(raw: string, opts?: { dev?: boolean }): AppRoute {
  const cleaned = raw.replace(/^#/, "").trim();
  if (!cleaned || cleaned === "/") {
    return { name: "library" };
  }
  const [pathPart, queryPart = ""] = cleaned.split("?", 2);
  const segments = (pathPart ?? "")
    .split("/")
    .filter(Boolean)
    .map(safeDecodeURIComponent);
  const query = new URLSearchParams(queryPart);

  const head = segments[0];
  switch (head) {
    case "subscriptions":
      return segments[1]
        ? { name: "subscriptions", subscriptionId: segments[1] }
        : { name: "subscriptions" };
    case "graph":
      return segments[1]
        ? { name: "graph", paperId: segments[1] }
        : { name: "graph" };
    case "discover":
      return { name: "discover" };
    case "reader": {
      const paperId = segments[1] ?? "";
      if (!paperId) return { name: "library" };
      const attachmentId = query.get("attachment") || undefined;
      const pageRaw = query.get("page");
      const pageNum = pageRaw ? Number.parseInt(pageRaw, 10) : NaN;
      const page = Number.isFinite(pageNum) && pageNum > 0 ? pageNum : undefined;
      let locator: Locator | undefined;
      const locRaw = query.get("loc");
      if (locRaw) {
        try {
          const parsed = JSON.parse(locRaw) as Partial<Locator>;
          if (parsed && typeof parsed === "object") {
            locator = {
              attachment_id:
                typeof parsed.attachment_id === "string" && parsed.attachment_id
                  ? parsed.attachment_id
                  : attachmentId ?? "",
              sha256: typeof parsed.sha256 === "string" ? parsed.sha256 : "",
              page_index:
                typeof parsed.page_index === "number" && Number.isFinite(parsed.page_index)
                  ? Math.max(0, Math.trunc(parsed.page_index))
                  : page
                    ? page - 1
                    : 0,
              page_label: typeof parsed.page_label === "string" ? parsed.page_label : undefined,
              rects: sanitizeLocatorRects(parsed.rects),
              quote: typeof parsed.quote === "string" ? parsed.quote : undefined,
            };
          }
        } catch {
          // Ignore malformed loc payload in URL hash cleanly.
        }
      }
      return locator
        ? { name: "reader", paperId, attachmentId, page, locator }
        : { name: "reader", paperId, attachmentId, page };
    }
    case "jobs":
      return { name: "jobs" };
    case "quick-paste":
      return { name: "quick-paste" };
    case "settings":
      return { name: "settings", section: normalizeSettingsSection(segments[1]) };
    case "ui-gallery":
      if (!import.meta.env.PROD && (opts?.dev ?? Boolean(import.meta.env.DEV))) {
        return { name: "ui-gallery" };
      }
      return { name: "library" };
    case "library":
    default:
      return { name: "library" };
  }
}

export function formatRoute(route: AppRoute): string {
  switch (route.name) {
    case "library":
      return "#/library";
    case "subscriptions":
      return route.subscriptionId
        ? `#/subscriptions/${encodeURIComponent(route.subscriptionId)}`
        : "#/subscriptions";
    case "graph":
      return route.paperId ? `#/graph/${encodeURIComponent(route.paperId)}` : "#/graph";
    case "discover":
      return "#/discover";
    case "reader": {
      const q = new URLSearchParams();
      if (route.attachmentId) q.set("attachment", route.attachmentId);
      if (route.page && route.page > 0) q.set("page", String(route.page));
      if (
        route.locator &&
        (route.locator.rects?.length ||
          route.locator.quote ||
          route.locator.page_label ||
          route.locator.sha256)
      ) {
        q.set(
          "loc",
          JSON.stringify({
            attachment_id: route.locator.attachment_id || route.attachmentId || "",
            sha256: route.locator.sha256 || undefined,
            page_index: route.locator.page_index,
            page_label: route.locator.page_label || undefined,
            rects: route.locator.rects?.length ? route.locator.rects : undefined,
            quote: route.locator.quote || undefined,
          }),
        );
      }
      const qs = q.toString();
      const base = `#/reader/${encodeURIComponent(route.paperId)}`;
      return qs ? `${base}?${qs}` : base;
    }
    case "jobs":
      return "#/jobs";
    case "quick-paste":
      return "#/quick-paste";
    case "settings": {
      const sec = normalizeSettingsSection(route.section);
      return sec === "general" ? "#/settings" : `#/settings/${encodeURIComponent(sec)}`;
    }
    default:
      return !import.meta.env.PROD && route.name === "ui-gallery" ? "#/ui-gallery" : "#/library";
  }
}

export type RouteListener = (route: AppRoute, prev: AppRoute) => void;

export interface Router {
  current(): AppRoute;
  navigate(route: AppRoute, opts?: { replace?: boolean }): void;
  back(): void;
  subscribe(listener: RouteListener): () => void;
  start(): () => void;
}

export function createHashRouter(initialHash?: string): Router {
  let active = parseRoute(
    initialHash ?? (typeof window !== "undefined" ? window.location.hash : "#/library"),
  );
  const listeners = new Set<RouteListener>();

  function emit(next: AppRoute): void {
    const prev = active;
    if (formatRoute(next) === formatRoute(prev)) return;
    active = next;
    for (const fn of [...listeners]) {
      fn(active, prev);
    }
  }

  function current(): AppRoute {
    return active;
  }

  function navigate(route: AppRoute, opts?: { replace?: boolean }): void {
    const nextHash = formatRoute(route);
    const parsed = parseRoute(nextHash);
    if (typeof window !== "undefined") {
      if (opts?.replace) {
        window.history.replaceState(null, "", nextHash);
      } else if (window.location.hash !== nextHash) {
        window.location.hash = nextHash;
      }
    }
    emit(parsed);
  }

  function back(): void {
    if (typeof window !== "undefined" && window.history.length > 1) {
      window.history.back();
      return;
    }
    navigate({ name: "library" });
  }

  function subscribe(listener: RouteListener): () => void {
    listeners.add(listener);
    return () => {
      listeners.delete(listener);
    };
  }

  function start(): () => void {
    if (typeof window === "undefined") {
      return () => {};
    }
    const onHashChange = () => {
      emit(parseRoute(window.location.hash));
    };
    window.addEventListener("hashchange", onHashChange);
    return () => {
      window.removeEventListener("hashchange", onHashChange);
    };
  }

  return { current, navigate, back, subscribe, start };
}
