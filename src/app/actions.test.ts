import { afterEach, describe, expect, test } from "bun:test";
import { navigate, router } from "../shell/app";
import { createActionHandlers, handleAppWindowKeyDown } from "./actions";

describe("overlay.escape coordination", () => {
  afterEach(() => {
    navigate({ name: "library" });
  });

  test("overlay.escape does not navigate away from reader route (ReaderView owns layered Escape)", async () => {
    navigate({ name: "reader", paperId: "p-esc", attachmentId: "att-esc" });
    expect(router.current().name).toBe("reader");

    const handlers = createActionHandlers(() => {});
    await handlers["overlay.escape"]!.run();

    expect(router.current().name).toBe("reader");
  });

  test("Escape inside an editable input blurs the field instead of leaving Settings", () => {
    navigate({ name: "settings", section: "general" });
    let blurred = false;
    let actionCalled = false;
    const fakeInput = {
      tagName: "INPUT",
      isContentEditable: false,
      blur: () => {
        blurred = true;
      },
    };
    const fakeEvent = {
      key: "Escape",
      isComposing: false,
      keyCode: 27,
      defaultPrevented: false,
      target: fakeInput,
    } as unknown as KeyboardEvent;

    handleAppWindowKeyDown(
      fakeEvent,
      {
        handleKeyDown: () => {
          actionCalled = true;
          return true;
        },
      },
      () => {},
    );

    expect(blurred).toBe(true);
    expect(actionCalled).toBe(false);
    expect(router.current().name).toBe("settings");
  });
});
