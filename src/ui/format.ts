import { currentLocale, isPseudoLocale } from "mygo-runtime/i18n";

function resolveIntlLocale(locale?: string): string {
  const raw = locale?.trim() || currentLocale() || "en";
  if (isPseudoLocale(raw)) return "en";
  return raw;
}

/** Formats a numeric value using Intl.NumberFormat for the active locale. */
export function formatNumber(
  value: number,
  locale?: string,
  options?: Intl.NumberFormatOptions,
): string {
  return new Intl.NumberFormat(resolveIntlLocale(locale), options).format(value);
}

/** Formats a Unix millisecond timestamp as a localized date (medium style by default). */
export function formatDate(
  ms: number,
  locale?: string,
  options?: Intl.DateTimeFormatOptions,
): string {
  return new Intl.DateTimeFormat(
    resolveIntlLocale(locale),
    options ?? { dateStyle: "medium" },
  ).format(new Date(ms));
}

/** Formats a Unix millisecond timestamp as a localized date and short time. */
export function formatDateTime(ms: number, locale?: string): string {
  return new Intl.DateTimeFormat(resolveIntlLocale(locale), {
    dateStyle: "medium",
    timeStyle: "short",
  }).format(new Date(ms));
}

/** Formats a Unix millisecond timestamp relative to nowMs using Intl.RelativeTimeFormat. */
export function formatRelativeTime(
  ms: number,
  locale?: string,
  nowMs = Date.now(),
): string {
  const diffSec = (ms - nowMs) / 1000;
  const absSec = Math.abs(diffSec);
  const rtf = new Intl.RelativeTimeFormat(resolveIntlLocale(locale), {
    numeric: "auto",
  });

  if (absSec < 45) {
    return rtf.format(Math.round(diffSec), "second");
  }
  const diffMin = diffSec / 60;
  if (Math.abs(diffMin) < 45) {
    return rtf.format(Math.round(diffMin), "minute");
  }
  const diffHour = diffMin / 60;
  if (Math.abs(diffHour) < 22) {
    return rtf.format(Math.round(diffHour), "hour");
  }
  const diffDay = diffHour / 24;
  if (Math.abs(diffDay) < 26) {
    return rtf.format(Math.round(diffDay), "day");
  }
  const diffMonth = diffDay / 30;
  if (Math.abs(diffMonth) < 11) {
    return rtf.format(Math.round(diffMonth), "month");
  }
  return rtf.format(Math.round(diffDay / 365), "year");
}

/** Formats a byte count using locale-aware number formatting. */
export function formatBytesLocale(bytes: number, locale?: string): string {
  if (bytes < 1024) {
    return `${formatNumber(bytes, locale, { maximumFractionDigits: 0 })} B`;
  }
  const kb = bytes / 1024;
  if (kb < 1024) {
    return `${formatNumber(kb, locale, { maximumFractionDigits: 0 })} KB`;
  }
  const mb = kb / 1024;
  if (mb < 1024) {
    return `${formatNumber(mb, locale, { minimumFractionDigits: 1, maximumFractionDigits: 1 })} MB`;
  }
  return `${formatNumber(mb / 1024, locale, { minimumFractionDigits: 1, maximumFractionDigits: 1 })} GB`;
}
