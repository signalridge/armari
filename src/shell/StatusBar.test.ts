import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../api/client";
import type { JobStats } from "../api/ops.gen";
import { getActiveMessages } from "../i18n/localeState";
import { jobsStore, loadJobs } from "../features/jobs/state/jobs";
import { renderTemplateToString } from "./components.testkit";
import { renderStatusBar } from "./StatusBar";

const initial = jobsStore.get();

afterEach(() => {
  resetOpClient();
  jobsStore.set(initial);
});

const stats = (over: Partial<JobStats>): JobStats => ({
  queued: 0, running: 0, done: 0, failed: 0, skipped: 0, canceled: 0, total: 0, paused: false, ...over,
});

describe("status bar activity", () => {
  test("delayed maintenance jobs do not read as paper processing", async () => {
    const m = getActiveMessages();
    setOpClientForTests({
      job: {
        list: async (req: { kinds?: string[] }) => ({
          items: [],
          // Only maintenance sweeps are queued; every paper job is done.
          stats: req.kinds ? stats({ done: 6, total: 6 }) : stats({ done: 6, queued: 2, total: 8 }),
        }),
      },
    } as never);
    await loadJobs(true);
    const html = renderTemplateToString(renderStatusBar({ name: "library" }));
    expect(html).toContain(m.statusIdle());
    expect(html).not.toContain(m.statusProcessingShort(6, 8));
  });

  test("queued paper jobs show as processing", async () => {
    const m = getActiveMessages();
    setOpClientForTests({
      job: {
        list: async (req: { kinds?: string[] }) => ({
          items: [],
          stats: req.kinds ? stats({ done: 3, running: 1, queued: 1, total: 5 }) : stats({ done: 3, running: 1, queued: 3, total: 7 }),
        }),
      },
    } as never);
    await loadJobs(true);
    const html = renderTemplateToString(renderStatusBar({ name: "library" }));
    expect(html).toContain(m.statusProcessingShort(3, 5));
  });
});
