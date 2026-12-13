import { appStore, isCompactDetailViewport, openDetailDrawer } from "../../../shell/app";
import { selectGraphNode } from "../state/graph";

/** Selects a graph node and, on compact viewports, opens the inspector drawer for it. */
export function activateGraphNode(nodeId: string): void {
  void selectGraphNode(nodeId);
  if (isCompactDetailViewport(appStore.get().viewportWidth)) {
    openDetailDrawer();
  }
}
