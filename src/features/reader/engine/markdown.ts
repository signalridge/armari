/**
 * Safe Markdown renderer conforming to spec.md §12.3:
 * escapes all raw HTML, disallows scripts, inline event handlers, and remote
 * image/resource loading, and only allows safe link schemes.
 */

function escapeHtml(raw: string): string {
  return raw
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

function isSafeUrl(url: string): boolean {
  const trimmed = url.trim().toLowerCase();
  return (
    trimmed.startsWith("https://") ||
    trimmed.startsWith("http://") ||
    trimmed.startsWith("armari://")
  );
}

function isExternalUrl(url: string): boolean {
  const trimmed = url.trim().toLowerCase();
  return trimmed.startsWith("https://") || trimmed.startsWith("http://");
}

function renderInline(escaped: string): string {
  let out = escaped.replaceAll("\u0000", "");
  // Inline code first so formatting markers inside backticks stay literal.
  const codeTokens: string[] = [];
  out = out.replace(/`([^`\n]+)`/g, (_m, code: string) => {
    const idx = codeTokens.length;
    codeTokens.push(`<code class="armari-md-code">${code}</code>`);
    return `\u0000CODE${idx}\u0000`;
  });

  // Images are rendered as safe text placeholders (no remote resource loading per §12.3).
  out = out.replace(/!\[([^\]]*)\]\(([^)]+)\)/g, (_m, alt: string) => {
    return `<span class="armari-md-img-placeholder">[${alt || "image"}]</span>`;
  });

  // Safe links (stored as placeholders so emphasis markers in URLs are not rewritten,
  // and skipped when the URL contains inline code placeholders).
  const linkTokens: string[] = [];
  out = out.replace(/\[([^\]]+)\]\(([^)\s]+)\)/g, (match, label: string, rawUrl: string) => {
    if (rawUrl.includes("\u0000CODE")) {
      return match;
    }
    const unescapedUrl = rawUrl.replaceAll("&amp;", "&");
    if (!isSafeUrl(unescapedUrl)) {
      return `${label} (${rawUrl})`;
    }
    const renderedLabel = label
      .replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>")
      .replace(/\*([^*\n]+)\*/g, "<em>$1</em>");
    const targetAttr = isExternalUrl(unescapedUrl) ? ` target="_blank"` : "";
    const idx = linkTokens.length;
    linkTokens.push(
      `<a href="${rawUrl}"${targetAttr} rel="noopener noreferrer" class="armari-md-link">${renderedLabel}</a>`,
    );
    return `\u0000LINK${idx}\u0000`;
  });

  out = out.replace(/\*\*([^*\n]+)\*\*/g, "<strong>$1</strong>");
  out = out.replace(/\*([^*\n]+)\*/g, "<em>$1</em>");

  out = out.replace(/\u0000LINK(\d+)\u0000/g, (_m, idxStr: string) => {
    return linkTokens[Number(idxStr)] ?? "";
  });
  out = out.replace(/\u0000CODE(\d+)\u0000/g, (_m, idxStr: string) => {
    return codeTokens[Number(idxStr)] ?? "";
  });

  return out;
}

export function renderSafeMarkdown(markdown: string): string {
  const lines = markdown.replaceAll("\r\n", "\n").split("\n");
  const blocks: string[] = [];
  let inCode = false;
  let codeLines: string[] = [];
  let listType: "ul" | "ol" | null = null;
  let listItems: string[] = [];

  const flushList = () => {
    if (!listType || listItems.length === 0) return;
    blocks.push(`<${listType}>${listItems.join("")}</${listType}>`);
    listType = null;
    listItems = [];
  };

  for (const rawLine of lines) {
    if (rawLine.trimStart().startsWith("```")) {
      flushList();
      if (inCode) {
        blocks.push(`<pre class="armari-md-pre"><code>${escapeHtml(codeLines.join("\n"))}</code></pre>`);
        codeLines = [];
        inCode = false;
      } else {
        inCode = true;
      }
      continue;
    }

    if (inCode) {
      codeLines.push(rawLine);
      continue;
    }

    const trimmed = rawLine.trim();
    if (!trimmed) {
      flushList();
      continue;
    }

    const headingMatch = /^(#{1,4})\s+(.+)$/.exec(trimmed);
    if (headingMatch) {
      flushList();
      const level = headingMatch[1]!.length;
      const content = renderInline(escapeHtml(headingMatch[2]!));
      blocks.push(`<h${level}>${content}</h${level}>`);
      continue;
    }

    if (trimmed.startsWith(">")) {
      flushList();
      const content = renderInline(escapeHtml(trimmed.slice(1).trimStart()));
      blocks.push(`<blockquote>${content}</blockquote>`);
      continue;
    }

    const ulMatch = /^[-*+]\s+(.+)$/.exec(trimmed);
    if (ulMatch) {
      if (listType !== "ul") {
        flushList();
        listType = "ul";
      }
      listItems.push(`<li>${renderInline(escapeHtml(ulMatch[1]!))}</li>`);
      continue;
    }

    const olMatch = /^\d+\.\s+(.+)$/.exec(trimmed);
    if (olMatch) {
      if (listType !== "ol") {
        flushList();
        listType = "ol";
      }
      listItems.push(`<li>${renderInline(escapeHtml(olMatch[1]!))}</li>`);
      continue;
    }

    flushList();
    blocks.push(`<p>${renderInline(escapeHtml(trimmed))}</p>`);
  }

  if (inCode) {
    blocks.push(`<pre class="armari-md-pre"><code>${escapeHtml(codeLines.join("\n"))}</code></pre>`);
  }
  flushList();

  return blocks.join("\n");
}
