import { html, nothing, type TemplateResult } from "lit-html";
import { ref } from "lit-html/directives/ref.js";
import type { OutlineNode } from "../engine/types";
import { useMessages } from "../../../i18n/i18n";
import { readerIcon } from "./icons";
import { goToPage, navigateWithHistory } from "./readerState";

const collapsedNodes = new Set<string>();
const lastScrolledOutlineByRoot = new WeakMap<Element, string>();

function syncOutlineActiveIntoView(activeKey: string): (el: Element | undefined) => void {
  return (el) => {
    if (!el || (el as { isConnected?: boolean }).isConnected === false) return;
    if (lastScrolledOutlineByRoot.get(el) === activeKey) return;
    lastScrolledOutlineByRoot.set(el, activeKey);
    queueMicrotask(() => {
      if ((el as { isConnected?: boolean }).isConnected === false) return;
      const activeLine = el.querySelector?.<HTMLElement>(".reader-outline-line.is-active");
      activeLine?.scrollIntoView?.({ block: "nearest" });
    });
  };
}

function nodeKey(node: OutlineNode, path: string): string {
  return `${path}:${node.id}:${node.pageIndex ?? "x"}`;
}

/**
 * The one outline entry to highlight for the page in view: the nearest entry at or above `activePage`
 * (largest start page not past it) and, when several start on that same page, the first of them in
 * document order. Scroll position is page-granular here, so one entry is the honest answer; marking
 * every entry on the page made two headings light up at once.
 */
export function findActiveOutlineNode(nodes: OutlineNode[], activePage: number): OutlineNode | null {
  const best: { node: OutlineNode | null; page: number } = { node: null, page: -1 };
  const visit = (list: OutlineNode[]): void => {
    for (const node of list) {
      if (node.pageIndex !== null) {
        const page = node.pageIndex + 1;
        if (page <= activePage && page > best.page) {
          best.node = node;
          best.page = page;
        }
      }
      visit(node.items);
    }
  };
  visit(nodes);
  return best.node;
}

export interface OutlineTreeProps {
  nodes: OutlineNode[];
  activePage: number;
  onChanged: () => void;
}

function renderOutlineNodes(
  nodes: OutlineNode[],
  activeNode: OutlineNode | null,
  depth: number,
  prefix: string,
  onChanged: () => void,
): TemplateResult[] {
  const { m } = useMessages();
  return nodes.map((node, index) => {
    const key = nodeKey(node, `${prefix}.${index}`);
    const hasChildren = node.items.length > 0;
    const isCollapsed = collapsedNodes.has(key);
    const pageNumber = node.pageIndex !== null ? node.pageIndex + 1 : null;
    const isActive = node === activeNode;
    const titleText = node.title || m.readerOutlineUntitled();
    return html`
      <li
        class="reader-outline-item"
        role="treeitem"
        aria-expanded=${hasChildren ? (isCollapsed ? "false" : "true") : "false"}
      >
        <div
          class="reader-outline-line ${isActive ? "is-active" : ""}"
          style=${depth > 0 ? `--tree-depth: ${depth}` : nothing}
        >
          ${hasChildren
            ? html`
                <button
                  type="button"
                  class="reader-outline-toggle"
                  aria-label=${isCollapsed ? m.readerOutlineExpand() : m.readerOutlineCollapse()}
                  title=${isCollapsed ? m.readerOutlineExpand() : m.readerOutlineCollapse()}
                  aria-expanded=${isCollapsed ? "false" : "true"}
                  @click=${(ev: Event) => {
                    ev.stopPropagation();
                    if (collapsedNodes.has(key)) {
                      collapsedNodes.delete(key);
                    } else {
                      collapsedNodes.add(key);
                    }
                    onChanged();
                  }}
                >
                  ${readerIcon(isCollapsed ? "chevron-right" : "chevron-down", 12)}
                </button>
              `
            : html`<span class="reader-outline-spacer" aria-hidden="true"></span>`}

          <button
            type="button"
            class="reader-outline-btn"
            aria-current=${isActive ? "location" : nothing}
            ?disabled=${pageNumber === null}
            title=${titleText}
            @click=${() => {
              if (pageNumber !== null) {
                navigateWithHistory(pageNumber);
              }
            }}
          >
            <span class="reader-outline-title" title=${titleText}>${titleText}</span>
            ${pageNumber !== null
              ? html`<span class="reader-outline-page">${pageNumber}</span>`
              : nothing}
          </button>
        </div>

        ${hasChildren && !isCollapsed
          ? html`
              <ul class="reader-outline-tree" role="group">
                ${renderOutlineNodes(node.items, activeNode, depth + 1, `${prefix}.${index}`, onChanged)}
              </ul>
            `
          : nothing}
      </li>
    `;
  });
}

export function renderOutlineTree(props: OutlineTreeProps): TemplateResult {
  const { m } = useMessages();
  if (props.nodes.length === 0) {
    return html`<div class="reader-empty-sidebar">${m.readerOutlineEmpty()}</div>`;
  }
  const activeNode = findActiveOutlineNode(props.nodes, props.activePage);
  const activeKey = `${props.activePage}:${activeNode?.id ?? ""}`;
  return html`
    <ul class="reader-outline-tree" role="tree" ${ref(syncOutlineActiveIntoView(activeKey))}>
      ${renderOutlineNodes(props.nodes, activeNode, 0, "root", props.onChanged)}
    </ul>
  `;
}
