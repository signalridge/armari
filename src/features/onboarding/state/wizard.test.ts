import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import type { SetupRequest } from "../../../mygo";
import {
  WIZARD_MODES,
  finishWizard,
  initialWizardState,
  loadWizardSetup,
  pickWizardLibraryDir,
  setWizardLibraryDir,
  registerWizardCompletion,
  setWizardHostForTests,
  submitWizard,
  wizardBack,
  wizardCanGoBack,
  wizardCanSubmit,
  wizardNext,
  wizardRequest,
  wizardSetLibraryDir,
  wizardSetMode,
  wizardSetName,
  wizardStore,
  wizardSubmitFailed,
  wizardSubmitStarted,
  wizardSubmitSucceeded,
  type WizardHost,
  type WizardState,
} from "./wizard";

const DIR = "/data/armari/library";

function open(over: Partial<WizardState> = {}): WizardState {
  return { ...initialWizardState(), checking: false, open: true, libraryDir: DIR, defaultLibraryDir: DIR, ...over };
}

describe("wizard state machine", () => {
  test("starts offline on the network page (M-C-30)", () => {
    const s = initialWizardState();
    expect(s.mode).toBe("offline");
    expect(s.step).toBe("network");
    expect(s.name).toBeNull();
  });

  test("lists the four modes of spec 13.3, offline first", () => {
    expect([...WIZARD_MODES]).toEqual(["offline", "no_upstream", "identifiers_only", "identifiers_and_title"]);
  });

  test("next moves network to library only; back returns", () => {
    const s0 = open();
    const s1 = wizardNext(s0);
    expect(s1.step).toBe("library");
    expect(wizardNext(s1)).toBe(s1); // the library page advances by submitting
    expect(wizardCanGoBack(s0)).toBe(false);
    expect(wizardBack(s1).step).toBe("network");
    expect(wizardBack(s0)).toBe(s0);
  });

  test("the choice survives going back and forth", () => {
    let s = wizardSetMode(open(), "identifiers_only");
    s = wizardSetName(wizardNext(s), "Thesis");
    s = wizardBack(s);
    expect(s.mode).toBe("identifiers_only");
    expect(wizardNext(s).name).toBe("Thesis");
  });

  test("an untouched or blank name stays empty so the host keeps the default name", () => {
    expect(wizardRequest(open()).libraryName).toBe("");
    expect(wizardRequest(wizardSetName(open(), "   ")).libraryName).toBe("");
    expect(wizardRequest(wizardSetName(open(), "  Thesis ")).libraryName).toBe("Thesis");
  });

  test("the request carries mode, folder and name", () => {
    const s = wizardSetLibraryDir(wizardSetMode(wizardSetName(open(), "Lab"), "no_upstream"), " /x/y ");
    expect(wizardRequest(s)).toEqual({ libraryName: "Lab", libraryDir: "/x/y", networkMode: "no_upstream" });
  });

  test("submit needs the library page and a folder, and is blocked while running", () => {
    const lib = wizardNext(open());
    expect(wizardCanSubmit(open())).toBe(false);
    expect(wizardCanSubmit(lib)).toBe(true);
    expect(wizardCanSubmit(wizardSetLibraryDir(lib, "  "))).toBe(false);
    const busy = wizardSubmitStarted(lib);
    expect(wizardCanSubmit(busy)).toBe(false);
    expect(wizardCanGoBack(busy)).toBe(false);
  });

  test("success moves to done and there is no way back; failure stays and reports", () => {
    const busy = wizardSubmitStarted(wizardNext(open()));
    const done = wizardSubmitSucceeded(busy);
    expect(done.step).toBe("done");
    expect(done.submitting).toBe(false);
    expect(wizardCanGoBack(done)).toBe(false);
    expect(wizardBack(done)).toBe(done);
    const failed = wizardSubmitFailed(busy, "nope");
    expect(failed.step).toBe("library");
    expect(failed.error).toBe("nope");
    expect(wizardSetName(failed, "x").error).toBeNull(); // editing clears the stale error
  });
});

describe("wizard host actions", () => {
  const calls: SetupRequest[] = [];
  let status: Awaited<ReturnType<WizardHost["status"]>>;
  let failWith: Error | null;
  let picked: string;

  beforeEach(() => {
    calls.length = 0;
    failWith = null;
    picked = "";
    status = { needed: true, defaultLibraryDir: DIR, defaultNetworkMode: "offline", dataDir: "/data" };
    wizardStore.set({ ...initialWizardState(), checking: true });
    setWizardHostForTests({
      isDesktop: () => true,
      status: async () => status,
      complete: async (req) => {
        calls.push(req);
        if (failWith) throw failWith;
        return { libraryId: "lib-1" };
      },
      pickDirectory: async () => picked,
    });
  });
  afterEach(() => {
    setWizardHostForTests();
    registerWizardCompletion(() => {});
    wizardStore.reset();
  });

  test("opens with the host's proposal when no library exists", async () => {
    expect(await loadWizardSetup()).toBe(true);
    const s = wizardStore.get();
    expect(s.open).toBe(true);
    expect(s.checking).toBe(false);
    expect(s.libraryDir).toBe(DIR);
    expect(s.mode).toBe("offline");
  });

  test("stays closed when a library exists, the host cannot answer, or this is not the desktop", async () => {
    status = { needed: false, defaultLibraryDir: "", defaultNetworkMode: "offline", dataDir: "/data" };
    expect(await loadWizardSetup()).toBe(false);
    expect(wizardStore.get().open).toBe(false);
    expect(wizardStore.get().checking).toBe(false);

    wizardStore.set({ ...initialWizardState(), checking: true });
    status = null;
    expect(await loadWizardSetup()).toBe(false);
    expect(wizardStore.get().open).toBe(false);

    wizardStore.set({ ...initialWizardState(), checking: true });
    setWizardHostForTests({ isDesktop: () => false, status: async () => status, complete: async () => ({ libraryId: "" }), pickDirectory: async () => "" });
    expect(await loadWizardSetup()).toBe(false);
    expect(wizardStore.get().checking).toBe(false);
  });

  test("a cloud-synced folder shows the warning and a plain one clears it", async () => {
    let synced = true;
    setWizardHostForTests({
      isDesktop: () => true,
      status: async () => status,
      complete: async () => ({ libraryId: "" }),
      pickDirectory: async () => "",
      isCloudSyncedDir: async () => synced,
    });
    await loadWizardSetup();
    await Promise.resolve();
    expect(wizardStore.get().cloudSynced).toBe(true);
    synced = false;
    setWizardLibraryDir("/home/u/armari");
    await Promise.resolve();
    await Promise.resolve();
    expect(wizardStore.get().cloudSynced).toBe(false);
  });

  test("an unknown preselected mode falls back to offline", async () => {
    status = { needed: true, defaultLibraryDir: DIR, defaultNetworkMode: "bogus", dataDir: "/data" };
    await loadWizardSetup();
    expect(wizardStore.get().mode).toBe("offline");
  });

  test("submits the choices once and reaches the done page", async () => {
    await loadWizardSetup();
    wizardStore.update((s) => wizardSetMode(wizardNext(s), "identifiers_and_title"));
    wizardStore.update((s) => wizardSetName(s, "Thesis"));
    await submitWizard("Couldn't");
    expect(calls).toEqual([{ libraryName: "Thesis", libraryDir: DIR, networkMode: "identifiers_and_title" }]);
    expect(wizardStore.get().step).toBe("done");
  });

  test("a refused submission keeps the page, shows the reason and can be retried", async () => {
    await loadWizardSetup();
    wizardStore.update(wizardNext);
    failWith = new Error("library name already exists");
    await submitWizard("Couldn't create");
    expect(wizardStore.get().step).toBe("library");
    expect(wizardStore.get().error).toContain("Couldn't create");
    failWith = null;
    await submitWizard("Couldn't create");
    expect(wizardStore.get().step).toBe("done");
    expect(calls.length).toBe(2);
  });

  test("never submits from the network page", async () => {
    await loadWizardSetup();
    await submitWizard("x");
    expect(calls.length).toBe(0);
  });

  test("a picked folder replaces the proposal; a cancelled pick keeps it", async () => {
    await loadWizardSetup();
    picked = "/Volumes/Papers";
    await pickWizardLibraryDir("Pick");
    expect(wizardStore.get().libraryDir).toBe("/Volumes/Papers");
    picked = "";
    await pickWizardLibraryDir("Pick");
    expect(wizardStore.get().libraryDir).toBe("/Volumes/Papers");
  });

  test("finishing closes the wizard and loads the library once; only from the done page", async () => {
    let loaded = 0;
    registerWizardCompletion(() => {
      loaded += 1;
    });
    await loadWizardSetup();
    await finishWizard();
    expect(loaded).toBe(0);
    expect(wizardStore.get().open).toBe(true);
    wizardStore.update((s) => ({ ...s, step: "done" }));
    await finishWizard();
    expect(loaded).toBe(1);
    expect(wizardStore.get().open).toBe(false);
  });
});
