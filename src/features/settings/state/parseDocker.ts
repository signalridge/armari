import { formatOpError } from "../../../api/client";
import { isDesktopHost, parseServicesStatusHost, startParseServicesHost } from "../../../api/host";
import type { DockerResult } from "../../../mygo";
import { createStore } from "../../../ui/store";
import { probeServices } from "./settings";

/** What the "start parse services" row shows (spec section 8.5, P1). Desktop only. */
export interface ParseDockerState {
  /** Docker detection ran once for this page load. */
  checked: boolean;
  /** Docker CLI present (`not_running` means the daemon does not answer); null before detection. */
  docker: "not_installed" | "not_running" | "ready" | null;
  /** Start in progress; the first start pulls several GB of images and can take minutes. */
  busy: boolean;
  /** Outcome of the last start. */
  last: "started" | "not_running" | "failed" | null;
  /** Tail of the docker output after a failed start. */
  output: string;
  /** Local failure (for example the data directory is not writable). */
  error: string | null;
  /** Shows the row without a desktop host; set only by the ui-lint fixture hook. */
  seeded: boolean;
}

const initial = (): ParseDockerState => ({
  checked: false,
  docker: null,
  busy: false,
  last: null,
  output: "",
  error: null,
  seeded: false,
});

export const parseDockerStore = createStore<ParseDockerState>(initial());

/** The desktop host calls and the service probe the row needs; swapped in tests. */
export interface ParseDockerHost {
  isDesktop(): boolean;
  status(): Promise<DockerResult>;
  start(): Promise<DockerResult>;
  probe(): Promise<void>;
}

const desktopHost: ParseDockerHost = {
  isDesktop: isDesktopHost,
  status: parseServicesStatusHost,
  start: startParseServicesHost,
  probe: probeServices,
};

let host: ParseDockerHost = desktopHost;

/** Test hook: replaces the host; call with no argument to restore it. */
export function setParseDockerHostForTests(next?: ParseDockerHost): void {
  host = next ?? desktopHost;
}

export function resetParseDockerState(): void {
  parseDockerStore.set(initial());
}

/** Whether the row is shown: Docker is installed (desktop), or the ui-lint fixture seeded it. */
export function parseDockerAvailable(s: ParseDockerState = parseDockerStore.get()): boolean {
  return s.seeded || s.docker === "ready" || s.docker === "not_running";
}

/** Detects Docker once per page load. Without a desktop host it only marks the check done, so the row stays hidden and no re-render loop starts. */
export async function loadParseDockerStatus(): Promise<void> {
  const cur = parseDockerStore.get();
  if (cur.checked) return;
  parseDockerStore.update((s) => ({ ...s, checked: true }));
  if (!host.isDesktop()) return;
  try {
    const res = await host.status();
    const docker = res.state === "ready" || res.state === "not_running" ? res.state : "not_installed";
    parseDockerStore.update((s) => ({ ...s, docker }));
  } catch {
    parseDockerStore.update((s) => ({ ...s, docker: "not_installed" }));
  }
}

/**
 * Starts GROBID and docling-serve through Docker, then probes the configured
 * services so Settings shows them as available. Starting does not enable them.
 */
export async function startParseServices(): Promise<void> {
  const cur = parseDockerStore.get();
  if (cur.busy || !host.isDesktop()) return;
  parseDockerStore.update((s) => ({ ...s, busy: true, last: null, output: "", error: null }));
  try {
    const res = await host.start();
    if (res.state === "started") {
      parseDockerStore.update((s) => ({ ...s, busy: false, docker: "ready", last: "started" }));
      await host.probe();
    } else if (res.state === "not_installed") {
      parseDockerStore.update((s) => ({ ...s, busy: false, docker: "not_installed" }));
    } else if (res.state === "not_running") {
      parseDockerStore.update((s) => ({ ...s, busy: false, docker: "not_running", last: "not_running" }));
    } else {
      parseDockerStore.update((s) => ({ ...s, busy: false, last: "failed", output: res.output ?? "" }));
    }
  } catch (err) {
    parseDockerStore.update((s) => ({ ...s, busy: false, error: formatOpError(err) }));
  }
}
