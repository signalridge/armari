import { html, nothing, type TemplateResult } from "lit-html";
import "./graph.css";
import "./graphWorkspace.css";
import { navigate } from "../../../shell/app";
import { graphStore, loadGraph } from "../state/graph";
import { button, emptyState } from "../../../ui/controls";
import { icon } from "../../../ui/icons";
import { useMessages } from "../../../i18n/i18n";
import { renderExpandDialog } from "./GraphExpandDialog";
import { renderGraphInspector } from "./GraphInspector";
import { renderGraphPaperList } from "./GraphPaperList";
import { renderGraphStage } from "./GraphStage";

export function renderGraphView(): TemplateResult {
  const st = graphStore.get();
  const { m } = useMessages();
  const showMap = st.viewMode !== "list";

  return html`<div class="graph-body">
    <main class="main-col">
      ${st.unavailable || st.error
        ? html`<div class="warn-box ws-banner">
            <div class="ws-inline-nowrap">
              ${icon(st.unavailable ? "server-off" : "triangle-alert", 14)}
              <span class="grow">${st.error || m.serviceTemporarilyUnavailable()}</span>
              ${button({
                label: m.retryBtn(),
                size: "sm",
                variant: "secondary",
                onClick: () => void loadGraph(),
              })}
            </div>
            ${st.errorDetail
              ? html`<div class="ws-banner-detail" data-testid="graph-error-detail">${m.opErrDetailLine(st.errorDetail)}</div>`
              : nothing}
          </div>`
        : nothing}

      ${st.truncated
        ? html`<div class="warn-box ws-banner">
            <div class="ws-inline-nowrap">
              ${icon("triangle-alert", 14)}
              <span>${m.graphTruncatedNotice()}</span>
            </div>
          </div>`
        : nothing}

      ${st.nodes.length === 0
        ? st.error || st.unavailable
          ? nothing
          : emptyState({
              iconName: "git-fork",
              title: m.graphTitle(),
              description: m.graphEmptyDesc(),
              actions: button({
                label: m.viewBackToLibrary(),
                size: "sm",
                variant: "secondary",
                onClick: () => navigate({ name: "library" }),
              }),
            })
        : showMap
          ? renderGraphStage()
          : renderGraphPaperList({ wide: true })}
    </main>

    ${renderGraphInspector()}
    ${renderExpandDialog()}
  </div>`;
}
