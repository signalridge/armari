/** The four semantic highlight families; stored annotation colours (including legacy names) map onto them. */
export type SemanticHighlightId = "key" | "method" | "question" | "def";

/** Maps a stored annotation colour (semantic or legacy name) to its semantic family; unknown values read as "key". */
export function semanticHighlightId(color: string | undefined): SemanticHighlightId {
  switch (color) {
    case "method":
    case "green":
      return "method";
    case "question":
    case "pink":
      return "question";
    case "def":
    case "blue":
    case "purple":
      return "def";
    default:
      return "key";
  }
}

const MARK_VARS: Record<SemanticHighlightId, string> = {
  key: "var(--hl-key-line)",
  method: "var(--hl-method-line)",
  question: "var(--hl-question-line)",
  def: "var(--hl-def-line)",
};

/** Solid line colour token for an annotation colour, readable on both themes (used for markers next to text). */
export function annotationMarkColorVar(color: string | undefined): string {
  return MARK_VARS[semanticHighlightId(color)];
}
