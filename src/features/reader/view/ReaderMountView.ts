import type { TemplateResult } from "lit-html";
import { navigate } from "../../../shell/app";
import type { AppRoute } from "../../../shell/router";
import { useMessages } from "../../../i18n/i18n";
import { renderReaderView, type ReaderMountProps } from "./mount";

export type { ReaderMountProps };

/**
 * Renders the integrated PDF reader view for the active `reader` route.
 */
export function renderReaderMountView(route: Extract<AppRoute, { name: "reader" }>): TemplateResult {
  const { m } = useMessages();
  return renderReaderView({
    paperId: route.paperId,
    attachmentId: route.attachmentId,
    page: route.page,
    locator: route.locator,
    noAttachmentMessage: m.readerNoPdfAttachment(),
    onClose: () => navigate({ name: "library" }),
  });
}
