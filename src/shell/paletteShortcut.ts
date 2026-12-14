import { ACTION_TABLE_BY_ID } from "../api/actions.gen";
import { formatShortcut, parseAccelerator, type ActionDef } from "../ui/keyboard";
import type { UIPlatform } from "../ui/platform";

/** Resolves the formatted shortcut keycap text for the global command palette trigger. */
export function formatPaletteShortcut(actions: ActionDef[], platform: UIPlatform): string {
  const paletteAction = actions.find((a) => a.id === "palette.toggle");
  const spec =
    paletteAction !== undefined
      ? paletteAction.shortcut
      : parseAccelerator(ACTION_TABLE_BY_ID["palette.toggle"]?.defaultShortcut ?? "", platform) ?? undefined;
  return spec ? formatShortcut(spec, platform) : "";
}
