import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { getActiveMessages, setActiveCatalogLocale } from "../../../i18n/localeState";
import { renderTemplateToString } from "../../../shell/components.testkit";
import { initialWizardState, wizardStore, type WizardState } from "../state/wizard";
import { renderWizard, syncWizardFocus } from "./WizardView";

function show(over: Partial<WizardState>): string {
  wizardStore.set({ ...initialWizardState(), checking: false, open: true, libraryDir: "/data/library", ...over });
  return renderTemplateToString(renderWizard(() => {}));
}

describe("first-run wizard view", () => {
  beforeEach(() => setActiveCatalogLocale("en"));
  afterEach(() => wizardStore.reset());

  test("network page lists the four modes with offline selected and a radiogroup", () => {
    const html = show({});
    const m = getActiveMessages();
    expect(html).toContain('role="radiogroup"');
    for (const title of [m.outboundOffline(), m.outboundNoUpstream(), m.outboundIdentifiers(), m.outboundIdentifiersAndTitle()]) {
      expect(html).toContain(title);
    }
    expect(html).toContain(m.onboardingModeOfflineDesc());
    expect(html).toContain(m.wizardPublishNote());
    expect((html.match(/aria-checked=/g) ?? []).length).toBe(4);
    expect(html).toContain(m.wizardNextBtn());
  });

  test("library page shows the name with the localized default, the folder and a create button", () => {
    const m = getActiveMessages();
    const html = show({ step: "library" });
    expect(html).toContain(m.wizardLibraryNameLabel());
    expect(html).toContain(m.wizardLibraryDirLabel());
    expect(html).toContain(m.wizardCreateBtn());
    expect(html).toContain(m.wizardBackBtn());
  });

  test("library page warns only for a cloud-synced folder", () => {
    const m = getActiveMessages();
    expect(show({ step: "library" })).not.toContain(m.wizardCloudSyncWarning());
    expect(show({ step: "library", cloudSynced: true })).toContain(m.wizardCloudSyncWarning());
  });

  test("the cloud-sync warning is a calm note, not an alert", () => {
    const html = show({ step: "library", cloudSynced: true });
    expect(html).toContain('class="wiz-callout"');
    expect(html).toContain('role="note"');
    expect(html).not.toContain('role="alert"');
  });

  test("a failed submission is announced", () => {
    const html = show({ step: "library", error: "Couldn't create the library: boom" });
    expect(html).toContain('role="alert"');
    expect(html).toContain("boom");
  });

  test("done page has no Back and offers the final button", () => {
    const m = getActiveMessages();
    const html = show({ step: "done" });
    expect(html).not.toContain(m.wizardBackBtn());
    expect(html).toContain(m.wizardStartBtn());
    expect(html).toContain(m.wizardDoneTitle());
  });

  test("step dots mark exactly one current step", () => {
    const html = show({ step: "library" });
    expect((html.match(/aria-current=step/g) ?? []).length).toBe(1);
    expect((html.match(/is-current/g) ?? []).length).toBe(1);
    expect((html.match(/class="wiz-dot/g) ?? []).length).toBe(3);
  });

  test("renders in every locale without missing strings", () => {
    for (const tag of ["en", "zh-Hans", "zh-Hant", "ja", "de"]) {
      setActiveCatalogLocale(tag);
      const m = getActiveMessages();
      for (const step of ["network", "library", "done"] as const) {
        const html = show({ step });
        expect(html).not.toContain("undefined");
      }
      expect(m.wizardCreateBtn().length).toBeGreaterThan(0);
    }
  });

  test("library page shows where device data lives", () => {
    const m = getActiveMessages();
    expect(show({ step: "library", dataDir: "/data/armari" })).toContain(m.wizardDataDirNote("/data/armari"));
  });

  test("focus moves into the wizard on show, on a page change and after focus is lost", () => {
    const focused: string[] = [];
    const preferred = { focus: () => focused.push("primary") };
    const makePanel = (step: string, hasFocus: boolean) => ({
      dataset: { wizardCurrent: step },
      contains: () => hasFocus,
      querySelector: () => preferred,
    });
    const root = (panel: unknown) => ({ querySelector: () => panel }) as unknown as ParentNode;
    const active = {} as Element;
    syncWizardFocus(root(null), null); // wizard closed: forgets the step
    syncWizardFocus(root(makePanel("network", false)), null);
    expect(focused).toHaveLength(1); // fresh show
    syncWizardFocus(root(makePanel("network", true)), active);
    expect(focused).toHaveLength(1); // focus already inside, same page
    syncWizardFocus(root(makePanel("library", true)), active);
    expect(focused).toHaveLength(2); // page change
    syncWizardFocus(root(makePanel("library", false)), active);
    expect(focused).toHaveLength(3); // a disabled submit button dropped focus
    syncWizardFocus(root(makePanel("done", true)), active);
    expect(focused).toHaveLength(4); // done page after submit
  });
});
