import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { patchProperties, saveProperties } from "../../../testGlobals";
import { downloadMarkdownFile } from "./ExportMarkdownModal";

let restoreGlobalProps: (() => void) | null = null;
let restoreUrlProps: (() => void) | null = null;

beforeEach(() => {
  restoreGlobalProps = saveProperties(globalThis, ["document", "setTimeout"]);
  restoreUrlProps = saveProperties(URL, ["createObjectURL", "revokeObjectURL"]);
});

afterEach(() => {
  restoreUrlProps?.();
  restoreUrlProps = null;
  restoreGlobalProps?.();
  restoreGlobalProps = null;
});

describe("ExportMarkdownModal", () => {
  test("downloadMarkdownFile defers URL.revokeObjectURL until after click", () => {
    let clickedDownload = "";
    let clickedHref = "";
    let revokedUrl = "";
    const scheduledRevokes: Array<() => void> = [];

    patchProperties(globalThis, {
      setTimeout: ((fn: () => void) => {
        scheduledRevokes.push(fn);
        return 1;
      }) as unknown as typeof setTimeout,
      document: {
        createElement: () => ({
          href: "",
          download: "",
          click() {
            clickedDownload = this.download;
            clickedHref = this.href;
          },
          remove() {},
        }),
        body: { appendChild: () => {} },
      },
    });
    URL.createObjectURL = () => "blob:armari-md-1";
    URL.revokeObjectURL = (u: string) => {
      revokedUrl = u;
    };

    downloadMarkdownFile("# Notes", "Smith 2024");
    expect(clickedDownload).toBe("smith-2024.md");
    expect(clickedHref).toBe("blob:armari-md-1");
    expect(revokedUrl).toBe("");
    expect(scheduledRevokes.length).toBe(1);
    scheduledRevokes[0]?.();
    expect(revokedUrl).toBe("blob:armari-md-1");
  });
});
