import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import type { OpClient } from "../../../api/ops.gen";
import {
  citationTemplateStore,
  loadCitationTemplate,
  resetCitationTemplateState,
  saveCitationTemplate,
  setCitationTemplateDraft,
} from "./citationTemplate";

afterEach(() => {
  resetCitationTemplateState();
  resetOpClient();
});

describe("citation template state", () => {
  test("loads the saved template and saves an edited one", async () => {
    const sent: string[] = [];
    setOpClientForTests({
      citationTemplate: {
        get: async () => ({ template: "{author}{year}", isDefault: true }),
        set: async (in_: { template: string }) => {
          sent.push(in_.template);
          return { template: in_.template, isDefault: false };
        },
      },
    } as unknown as OpClient);
    await loadCitationTemplate();
    expect(citationTemplateStore.get()).toMatchObject({ loaded: true, saved: "{author}{year}", draft: "{author}{year}" });
    setCitationTemplateDraft("  {first_author}-{year} ");
    expect(await saveCitationTemplate("saved")).toBe(true);
    expect(sent).toEqual(["{first_author}-{year}"]);
    expect(citationTemplateStore.get()).toMatchObject({ saved: "{first_author}-{year}", draft: "{first_author}-{year}", saving: false });
  });

  test("the server's validation message is kept beside the input and the draft stays", async () => {
    setOpClientForTests({
      citationTemplate: {
        get: async () => ({ template: "{author}{year}", isDefault: true }),
        set: async () => {
          throw new Error("unknown placeholder {nope} in citation key template");
        },
      },
    } as unknown as OpClient);
    await loadCitationTemplate();
    setCitationTemplateDraft("{nope}");
    expect(await saveCitationTemplate("saved")).toBe(false);
    const s = citationTemplateStore.get();
    expect(s.error).toContain("unknown placeholder");
    expect(s.draft).toBe("{nope}");
    expect(s.saved).toBe("{author}{year}");
  });

  test("an unavailable op leaves the row hidden", async () => {
    setOpClientForTests({
      citationTemplate: {
        get: async () => {
          throw new Error("local only");
        },
      },
    } as unknown as OpClient);
    await loadCitationTemplate();
    expect(citationTemplateStore.get().loaded).toBe(false);
  });
});
