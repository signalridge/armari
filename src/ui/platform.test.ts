import { afterEach, describe, expect, test } from "bun:test";
import { patchProperties, saveProperties } from "../testGlobals";
import {
  applyPlatformAttributes,
  formatClipboardPath,
  formatPlatformPath,
  normalizeOS,
  setCurrentHomeDir,
  triggerBlobDownload,
} from "./platform";

afterEach(() => {
  setCurrentHomeDir(null);
});

describe("formatPlatformPath", () => {
  test("preserves backslashes in valid Unix filenames on Linux and macOS", () => {
    expect(formatPlatformPath("/mnt/Lab/A\\B.pdf", "linux", false)).toBe("/mnt/Lab/A\\B.pdf");
    expect(formatPlatformPath("/mnt/Lab/A\\B.pdf", "mac", false)).toBe("/mnt/Lab/A\\B.pdf");
    expect(formatPlatformPath("/home/alice/A\\B.pdf", "linux", true, "/home/alice")).toBe(
      "~/A\\B.pdf",
    );
    expect(formatClipboardPath("/mnt/Lab/A\\B.pdf")).toBe("/mnt/Lab/A\\B.pdf");
  });

  test("only abbreviates the verified current user's home directory", () => {
    setCurrentHomeDir("/Users/alice/");
    expect(formatPlatformPath("/Users/alice/paper.pdf", "mac", true)).toBe("~/paper.pdf");
    expect(formatPlatformPath("/Users/alice", "mac", true)).toBe("~");
    expect(formatPlatformPath("/Users/colleague/paper.pdf", "mac", true)).toBe(
      "/Users/colleague/paper.pdf",
    );
    expect(formatPlatformPath("/Users/alice2/paper.pdf", "mac", true)).toBe(
      "/Users/alice2/paper.pdf",
    );

    // Without a known homeDir, never guess by regex.
    setCurrentHomeDir(null);
    expect(formatPlatformPath("/Users/colleague/paper.pdf", "mac", true)).toBe(
      "/Users/colleague/paper.pdf",
    );
    expect(formatPlatformPath("/home/colleague/paper.pdf", "linux", true)).toBe(
      "/home/colleague/paper.pdf",
    );
  });

  test("preserves Windows paths without ~ abbreviation", () => {
    expect(formatPlatformPath("C:\\Users\\alice\\paper.pdf", "win", true)).toBe(
      "C:\\Users\\alice\\paper.pdf",
    );
    expect(formatPlatformPath("C:\\Users\\alice\\paper.pdf", "win", false)).toBe(
      "C:\\Users\\alice\\paper.pdf",
    );
  });
});

describe("applyPlatformAttributes", () => {
  test("unsubscribes previous onPreferences listener before re-subscribing", () => {
    const restore = saveProperties(globalThis, ["document", "mygo"]);
    try {
      const listeners = new Set<(prefs: { reduceTransparency: boolean }) => void>();
      const dataset: Record<string, string> = {};
      patchProperties(globalThis, {
        document: { documentElement: { dataset } },
        mygo: {
          preferences: { reduceTransparency: false },
          on: (_name: string, fn: (prefs: { reduceTransparency: boolean }) => void) => {
            listeners.add(fn);
            return () => {
              listeners.delete(fn);
            };
          },
        },
      });

      applyPlatformAttributes("mac", true);
      applyPlatformAttributes("mac", true);
      applyPlatformAttributes("mac", true);
      expect(listeners.size).toBe(1);

      applyPlatformAttributes("linux", true);
      expect(listeners.size).toBe(0);
    } finally {
      restore();
    }
  });
});

describe("triggerBlobDownload & normalizeOS", () => {
  test("normalizeOS maps platform strings", () => {
    expect(normalizeOS("darwin")).toBe("mac");
    expect(normalizeOS("Windows")).toBe("win");
    expect(normalizeOS("linux")).toBe("linux");
  });

  test("triggerBlobDownload returns false without document and defers revokeObjectURL when present", () => {
    expect(triggerBlobDownload(new Blob(["hi"]), "note.txt")).toBe(false);

    const restoreGlobals = saveProperties(globalThis, ["document", "setTimeout"]);
    const restoreUrl = saveProperties(URL, ["createObjectURL", "revokeObjectURL"]);
    const scheduled: Array<{ fn: () => void; ms: number }> = [];
    const events: string[] = [];
    let revoked = "";
    try {
      const link = {
        href: "",
        download: "",
        click() {
          events.push(`click:${this.download}`);
        },
        remove() {
          events.push("remove");
        },
      };
      patchProperties(globalThis, {
        document: {
          createElement: () => link,
          body: {
            appendChild: () => {
              events.push("append");
            },
          },
        },
        setTimeout: ((fn: () => void, ms: number) => {
          scheduled.push({ fn, ms });
          return 1;
        }) as unknown as typeof setTimeout,
      });
      URL.createObjectURL = () => "blob:test-download";
      URL.revokeObjectURL = (u: string) => {
        revoked = u;
      };

      expect(triggerBlobDownload(new Blob(["hi"]), "paper.bib", 1234)).toBe(true);
      expect(events).toEqual(["append", "click:paper.bib", "remove"]);
      expect(revoked).toBe("");
      expect(scheduled.length).toBe(1);
      expect(scheduled[0]?.ms).toBe(1234);
      scheduled[0]?.fn();
      expect(revoked).toBe("blob:test-download");
    } finally {
      restoreUrl();
      restoreGlobals();
    }
  });
});
