import { afterEach, describe, expect, test } from "bun:test";
import { backupStore, backupWarningCount, resetBackupState, runBackup, runRestore, setBackupHostForTests, setBackupIncludeLinked } from "./backup";

afterEach(() => {
  setBackupHostForTests();
  resetBackupState();
});

describe("backup state", () => {
  test("a finished backup is recorded and passes the linked-attachments choice to the host", async () => {
    const seen: boolean[] = [];
    setBackupHostForTests({
      isDesktop: () => true,
      backup: async (linked) => {
        seen.push(linked);
        return { done: true, dir: "/b/armari-backup-1", files: 4, verified: 4 };
      },
      restore: async () => ({ done: false }),
    });
    setBackupIncludeLinked(true);
    const res = await runBackup();
    expect(res?.dir).toBe("/b/armari-backup-1");
    expect(seen).toEqual([true]);
    const s = backupStore.get();
    expect(s.busy).toBeNull();
    expect(s.lastBackup?.verified).toBe(4);
    expect(s.error).toBeNull();
  });

  test("a cancelled picker is neither a result nor an error and keeps the previous result", async () => {
    setBackupHostForTests({
      isDesktop: () => true,
      backup: async () => ({ done: false }),
      restore: async () => ({ done: false }),
    });
    backupStore.update((s) => ({ ...s, lastBackup: { done: true, dir: "/old", files: 1, verified: 1 } }));
    expect(await runBackup()).toBeNull();
    expect(backupStore.get().lastBackup?.dir).toBe("/old");
    expect(backupStore.get().error).toBeNull();
    expect(backupStore.get().busy).toBeNull();
  });

  test("a failed backup shows the message and frees the buttons", async () => {
    setBackupHostForTests({
      isDesktop: () => true,
      backup: async () => {
        throw new Error("disk full");
      },
      restore: async () => ({ done: false }),
    });
    expect(await runBackup()).toBeNull();
    const s = backupStore.get();
    expect(s.error).toContain("disk full");
    expect(s.busy).toBeNull();
  });

  test("restore closes the confirmation, records the new library folder, and runs one action at a time", async () => {
    let release: (v: { done: boolean; dataDir: string; libraryDir: string }) => void = () => {};
    const pending = new Promise<{ done: boolean; dataDir: string; libraryDir: string }>((r) => (release = r));
    let calls = 0;
    setBackupHostForTests({
      isDesktop: () => true,
      backup: async () => ({ done: false }),
      restore: () => {
        calls++;
        return pending;
      },
    });
    backupStore.update((s) => ({ ...s, confirmRestoreOpen: true }));
    const first = runRestore();
    expect(backupStore.get().busy).toBe("restore");
    expect(await runRestore()).toBeNull();
    expect(await runBackup()).toBeNull();
    expect(calls).toBe(1);
    release({ done: true, dataDir: "/r/data", libraryDir: "/r/data/library" });
    expect((await first)?.dataDir).toBe("/r/data");
    const s = backupStore.get();
    expect(s.confirmRestoreOpen).toBe(false);
    expect(s.lastRestore?.libraryDir).toBe("/r/data/library");
    expect(s.busy).toBeNull();
  });

  test("nothing runs without a desktop host", async () => {
    let called = false;
    setBackupHostForTests({
      isDesktop: () => false,
      backup: async () => {
        called = true;
        return { done: true };
      },
      restore: async () => ({ done: false }),
    });
    expect(await runBackup()).toBeNull();
    expect(called).toBe(false);
  });

  test("a failed backup drops the previous result so no stale folder is shown", async () => {
    setBackupHostForTests({
      isDesktop: () => true,
      backup: async () => {
        throw new Error("disk full");
      },
      restore: async () => ({ done: false }),
    });
    backupStore.update((s) => ({ ...s, lastBackup: { done: true, dir: "/old", files: 1, verified: 1 } }));
    await runBackup();
    expect(backupStore.get().lastBackup).toBeNull();
    expect(backupStore.get().error).toContain("disk full");
  });

  test("reported files are the warnings count, and absent means none", () => {
    expect(backupWarningCount(null)).toBe(0);
    expect(backupWarningCount({ done: true, dir: "/b" })).toBe(0);
    expect(backupWarningCount({ done: true, missing: 1, changed: 1, warnings: 2 })).toBe(2);
  });
});
