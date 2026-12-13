import type { Messages } from "../../../locales";
import type { IconName } from "../../../ui/icons";
import type { SidebarSelection } from "../state/types";

/** Copy and icon of the empty state of a library view without papers; `setupMcp` adds the MCP settings action. */
export interface BucketEmpty {
  iconName: IconName;
  title: string;
  description: string;
  setupMcp: boolean;
}

/** Each built-in bucket explains itself; collections, tags and smart filters share a generic message. */
export function bucketEmpty(selection: SidebarSelection, m: Messages): BucketEmpty {
  if (selection.kind === "bucket") {
    switch (selection.bucket) {
      case "mcp_added":
        return { iconName: "terminal", title: m.emptyMcpTitle(), description: m.emptyMcpDesc(), setupMcp: true };
      case "unread":
        return { iconName: "check", title: m.emptyUnreadTitle(), description: m.emptyUnreadDesc(), setupMcp: false };
      case "needs_review":
        return { iconName: "check", title: m.emptyReviewTitle(), description: m.emptyReviewDesc(), setupMcp: false };
      case "trash":
        return { iconName: "trash-2", title: m.emptyTrashTitle(), description: m.emptyTrashDesc(), setupMcp: false };
      default:
        break;
    }
  }
  return { iconName: "inbox", title: m.emptyBucketTitle(), description: m.emptyBucketDesc(), setupMcp: false };
}
