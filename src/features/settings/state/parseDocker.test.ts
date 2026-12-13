import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { DockerResult } from "../../../mygo";
import {
  loadParseDockerStatus,
  parseDockerAvailable,
  parseDockerStore,
  resetParseDockerState,
  setParseDockerHostForTests,
  startParseServices,
} from "./parseDocker";

beforeEach(() => resetParseDockerState());

afterEach(() => {
  setParseDockerHostForTests();
  resetParseDockerState();
});

function fakeHost(over: { desktop?: boolean; status?: DockerResult; start?: () => Promise<DockerResult>; probe?: () => Promise<void> }) {
  const calls = { status: 0, start: 0, probe: 0 };
  setParseDockerHostForTests({
    isDesktop: () => over.desktop ?? true,
    status: async () => {
      calls.status++;
      return over.status ?? { state: "ready" };
    },
    start: async () => {
      calls.start++;
      return over.start ? over.start() : { state: "started" };
    },
    probe: async () => {
      calls.probe++;
      await over.probe?.();
    },
  });
  return calls;
}

describe("parse services docker row", () => {
  test("the row is available only when Docker is detected, and detection runs once", async () => {
    const calls = fakeHost({ status: { state: "ready", version: "27.0.0" } });
    expect(parseDockerAvailable()).toBe(false);
    await loadParseDockerStatus();
    await loadParseDockerStatus();
    expect(calls.status).toBe(1);
    expect(parseDockerAvailable()).toBe(true);
  });

  test("no Docker means no row", async () => {
    fakeHost({ status: { state: "not_installed" } });
    await loadParseDockerStatus();
    expect(parseDockerStore.get().docker).toBe("not_installed");
    expect(parseDockerAvailable()).toBe(false);
  });

  test("without a desktop host nothing is detected or started, and the check is marked done once", async () => {
    const calls = fakeHost({ desktop: false });
    await loadParseDockerStatus();
    expect(parseDockerStore.get().checked).toBe(true);
    await startParseServices();
    expect(calls).toEqual({ status: 0, start: 0, probe: 0 });
    expect(parseDockerAvailable()).toBe(false);
  });

  test("a finished start probes the services once and runs one start at a time", async () => {
    let release: (r: DockerResult) => void = () => {};
    const pending = new Promise<DockerResult>((r) => (release = r));
    const calls = fakeHost({ start: () => pending });
    const first = startParseServices();
    expect(parseDockerStore.get().busy).toBe(true);
    await startParseServices();
    expect(calls.start).toBe(1);
    release({ state: "started", composeFile: "/d/compose.yaml" });
    await first;
    const s = parseDockerStore.get();
    expect(s.busy).toBe(false);
    expect(s.last).toBe("started");
    expect(calls.probe).toBe(1);
  });

  test("Docker not running is a calm result, not an error", async () => {
    const calls = fakeHost({ start: async () => ({ state: "not_running" }) });
    await startParseServices();
    const s = parseDockerStore.get();
    expect(s.last).toBe("not_running");
    expect(s.docker).toBe("not_running");
    expect(s.error).toBeNull();
    expect(s.busy).toBe(false);
    expect(calls.probe).toBe(0);
  });

  test("a failed compose keeps the docker output and does not probe", async () => {
    const calls = fakeHost({ start: async () => ({ state: "failed", output: "pull access denied" }) });
    await startParseServices();
    const s = parseDockerStore.get();
    expect(s.last).toBe("failed");
    expect(s.output).toContain("pull access denied");
    expect(calls.probe).toBe(0);
  });

  test("a host failure shows the message and frees the button", async () => {
    fakeHost({
      start: async () => {
        throw new Error("data dir not writable");
      },
    });
    await startParseServices();
    const s = parseDockerStore.get();
    expect(s.error).toContain("data dir not writable");
    expect(s.busy).toBe(false);
  });
});
