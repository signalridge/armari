import { describe, expect, test } from "bun:test";
import { getActiveMessages } from "../../../i18n/localeState";
import { bucketEmpty } from "./bucketEmpty";

const m = getActiveMessages();

describe("bucket empty states", () => {
  test("The Added-via-MCP bucket explains itself and offers MCP setup", () => {
    const e = bucketEmpty({ kind: "bucket", bucket: "mcp_added" }, m);
    expect(e.title).toBe(m.emptyMcpTitle());
    expect(e.description).toContain("MCP");
    expect(e.setupMcp).toBe(true);
  });

  test("other buckets have their own copy and no setup action", () => {
    for (const bucket of ["unread", "needs_review", "trash"] as const) {
      const e = bucketEmpty({ kind: "bucket", bucket }, m);
      expect(e.title).not.toBe(m.emptyBucketTitle());
      expect(e.setupMcp).toBe(false);
    }
  });

  test("collections and tags get the generic copy without the word bucket", () => {
    const e = bucketEmpty({ kind: "tag", tagName: "x" }, m);
    expect(e.title).toBe(m.emptyBucketTitle());
    expect(`${e.title} ${e.description}`.toLowerCase()).not.toContain("bucket");
  });
});
