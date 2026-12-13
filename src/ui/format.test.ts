import { describe, expect, test } from "bun:test";
import {
  formatBytesLocale,
  formatDate,
  formatDateTime,
  formatNumber,
  formatRelativeTime,
} from "./format";

describe("locale-aware formatting", () => {
  test("formats numbers according to locale", () => {
    expect(formatNumber(12345, "en")).toBe("12,345");
    expect(formatNumber(12345, "zh-Hans")).toBe("12,345");
    expect(formatNumber(12345, "zh-Hant")).toBe("12,345");
    expect(formatNumber(12345, "de")).toBe("12.345");
    expect(formatNumber(12345, "ar").length).toBeGreaterThan(0);
    expect(formatNumber(12345, "en-XA")).toBe("12,345");
  });

  test("formats dates according to locale", () => {
    const ts = Date.UTC(2026, 11, 5, 12, 0, 0);
    const en = formatDate(ts, "en");
    const zh = formatDate(ts, "zh-Hans");
    const zhHant = formatDate(ts, "zh-Hant");
    const de = formatDate(ts, "de");
    const ar = formatDate(ts, "ar");
    expect(en).toContain("2026");
    expect(en).toContain("Dec");
    expect(zh).toContain("2026");
    expect(zh).toContain("12");
    expect(zhHant).toContain("2026");
    expect(de).toContain("2026");
    expect(ar.length).toBeGreaterThan(0);
    expect(formatDateTime(ts, "en")).toContain("2026");
  });

  test("formats relative times according to locale", () => {
    const now = 1_700_000_000_000;
    expect(formatRelativeTime(now - 3 * 60_000, "en", now)).toBe("3 minutes ago");
    expect(formatRelativeTime(now - 3 * 60_000, "zh-Hans", now)).toBe("3分钟前");
    expect(formatRelativeTime(now - 24 * 3600_000, "en", now)).toBe("yesterday");
    expect(formatRelativeTime(now - 24 * 3600_000, "zh-Hans", now)).toBe("昨天");
  });

  test("formats byte sizes with localized numbers", () => {
    expect(formatBytesLocale(512, "en")).toBe("512 B");
    expect(formatBytesLocale(2048, "en")).toBe("2 KB");
    expect(formatBytesLocale(2.5 * 1024 * 1024, "de")).toBe("2,5 MB");
  });
});
