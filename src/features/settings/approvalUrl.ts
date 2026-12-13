/** Why an approval address was rejected before it was sent to the backend, or null when it is fine. */
export type ApprovalUrlProblem = "invalid" | "credentials";

/**
 * Client-side check of the address typed into Settings > External Service Approvals, mirroring
 * `device.NormalizeOrigin`: a full http(s) URL with a host and no embedded credentials. Catching it
 * here gives a localized inline hint instead of the backend's raw `unsupported scheme ""` error.
 */
export function approvalUrlProblem(raw: string): ApprovalUrlProblem | null {
  const text = raw.trim();
  if (!text) return "invalid";
  let url: URL;
  try {
    url = new URL(text);
  } catch {
    return "invalid";
  }
  if (url.protocol !== "http:" && url.protocol !== "https:") return "invalid";
  if (!url.hostname) return "invalid";
  if (url.username || url.password) return "credentials";
  return null;
}
