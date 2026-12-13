import { isMyGo, locale as mygoLocale } from "mygo-runtime";
import { messages, messagesIn, type Messages } from "../locales";

let activeLocale = "en";

export function setActiveCatalogLocale(tag: string): void {
  activeLocale = tag || "en";
}

export function getActiveCatalogLocale(): string {
  return activeLocale;
}

export function getActiveMessages(): Messages {
  const loc = activeLocale;
  if (isMyGo() && loc === mygoLocale()) {
    return messages;
  }
  return messagesIn(loc);
}
