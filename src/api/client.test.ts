import { afterEach, describe, expect, test } from "bun:test";
import { formatOpError, localizedOpErrorCodes, opErrorDetail, opErrorHeadline } from "./client";
import { ERROR_CODES } from "./errs.gen";
import { OpClientError } from "./ops.gen";
import { setActiveCatalogLocale } from "../i18n/localeState";

const LOCALES = ["en", "de", "ja", "zh-Hans", "zh-Hant"];

// Codes whose server message is specific and more useful than a generic sentence, or that are
// not user-facing failures. Every other errs.Code* must have a localized message.
const KEEPS_RAW_MESSAGE = new Set([
  "budgetTooSmall",
  "confirmationRequired",
  "schemaMismatch",
  "truncatedByBudget",
  "candidateCapReached",
  "notProcessed",
  "semanticUnavailable",
  "indexBuilding",
  "partialResults",
  "deprecated",
]);

function opErr(code: string, message: string): OpClientError {
  return new OpClientError({ code, message, retryable: false });
}

afterEach(() => setActiveCatalogLocale("en"));

describe("formatOpError", () => {
  test("every errs.Code is either localized or explicitly kept raw", () => {
    const codes: string[] = [...ERROR_CODES];
    expect(codes.length).toBeGreaterThan(20);
    const localized = new Set(localizedOpErrorCodes());
    const missing = codes.filter((c) => !localized.has(c) && !KEEPS_RAW_MESSAGE.has(c));
    expect(missing).toEqual([]);
    const stale = [...localized].filter((c) => !codes.includes(c));
    expect(stale).toEqual([]);
  });

  test("a localized code shows locale text, not the server message", () => {
    setActiveCatalogLocale("de");
    const err = opErr("notFound", "paper not found");
    const text = opErrorHeadline(err);
    expect(text).not.toBe("paper not found");
    expect(text).toContain("nicht gefunden");
    expect(opErrorDetail(err)).toBe("paper not found");
  });

  test("every localized code has distinct non-empty text in all five locales", () => {
    for (const code of localizedOpErrorCodes()) {
      const seen = new Map<string, string>();
      for (const loc of LOCALES) {
        setActiveCatalogLocale(loc);
        const text = opErrorHeadline(opErr(code, "raw server text"));
        expect(text.length).toBeGreaterThan(0);
        expect(text).not.toBe("raw server text");
        seen.set(loc, text);
      }
      expect(seen.get("de")).not.toBe(seen.get("en"));
      expect(seen.get("ja")).not.toBe(seen.get("en"));
    }
  });

  test("codes without a localized message keep the raw message and have no detail", () => {
    setActiveCatalogLocale("de");
    const err = opErr("budgetTooSmall", "budget 10 is below the minimum 50");
    expect(formatOpError(err)).toBe("budget 10 is below the minimum 50");
    expect(opErrorDetail(err)).toBeUndefined();
  });

  test("plain errors fall back to the raw message", () => {
    setActiveCatalogLocale("ja");
    expect(formatOpError(new Error("Failed to fetch"))).toBe("Failed to fetch");
    expect(opErrorDetail(new Error("Failed to fetch"))).toBeUndefined();
  });

  test("a JSON error envelope is parsed and localized", () => {
    setActiveCatalogLocale("en");
    const err = new Error(JSON.stringify({ code: "rateLimited", message: "quota exhausted", retryable: true }));
    expect(opErrorHeadline(err)).toMatch(/quota/i);
    expect(opErrorDetail(err)).toBe("quota exhausted");
  });

  test("detail is omitted when the server message equals the localized text", () => {
    setActiveCatalogLocale("en");
    const text = opErrorHeadline(opErr("busy", "x"));
    expect(opErrorDetail(opErr("busy", text))).toBeUndefined();
  });

  test("formatOpError keeps the specific server cause next to the generic headline", () => {
    setActiveCatalogLocale("en");
    const git = formatOpError(opErr("unavailable", "git executable not found"));
    expect(git).toContain("temporarily unavailable");
    expect(git).toContain("git executable not found");
    const dav = formatOpError(opErr("forbidden", "WebDAV server returned 403 Forbidden"));
    expect(dav).toContain("WebDAV server returned 403 Forbidden");
    setActiveCatalogLocale("de");
    expect(formatOpError(opErr("notFound", "paper not found"))).toMatch(/nicht gefunden.*\(paper not found\)/);
  });

  test("policyDenied wording is neutral in every locale, never blaming privacy", () => {
    for (const loc of LOCALES) {
      setActiveCatalogLocale(loc);
      const text = opErrorHeadline(opErr("policyDenied", "MCP tool is disabled in configuration"));
      expect(text).not.toMatch(/privacy|Datenschutz|プライバシー|隐私|隱私/i);
    }
    setActiveCatalogLocale("en");
    expect(opErrorHeadline(opErr("policyDenied", "x"))).toBe("Not allowed by the current settings or access policy.");
  });

  test("ambiguousSelector has its own message, not the conflict one", () => {
    setActiveCatalogLocale("en");
    expect(opErrorHeadline(opErr("ambiguousSelector", "x"))).not.toBe(opErrorHeadline(opErr("conflict", "x")));
  });
});

describe("invalid argument errors", () => {
  test("show a localized headline and keep the raw text as detail", () => {
    setActiveCatalogLocale("zh-Hans");
    const err = opErr("invalidArgument", 'device: invalid argument: unsupported scheme ""');
    expect(opErrorHeadline(err)).not.toContain("unsupported scheme");
    expect(opErrorDetail(err)).toBe('device: invalid argument: unsupported scheme ""');
  });
});
