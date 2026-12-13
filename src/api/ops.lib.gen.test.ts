import { describe, expect, test } from "bun:test";
import type {
  AnnotationCreateIn,
  AnnotationListIn,
  AnnotationUpdateIn,
  AnnotationView,
  ImportFileIn,
  MetadataApplyIn,
  OpContracts,
  PageResultAnnotationView,
  PaperDeleteIn,
  PaperDeleteOut,
  PaperGetOut,
  PaperListIn,
  PaperUpdateIn,
  ReferenceListIn,
  SmartFilterMoveIn,
  TagUpdateIn,
} from "./ops.gen";

describe("ops.gen TypeScript write and read contracts", () => {
  test("write operations expose requestId, dryRun, planToken, expectedRevision, and extra object merge patch", () => {
    const delIn: PaperDeleteIn = {
      requestId: "req-del-1",
      dryRun: true,
      planToken: "plan-tok-1",
      scope: { ids: ["paper-1"] },
    };

    const impIn: ImportFileIn = {
      requestId: "req-imp-1",
      dryRun: false,
      path: "/tmp/example.pdf",
      moveSource: true,
    };

    const updIn: PaperUpdateIn = {
      requestId: "req-upd-1",
      expectedRevision: 3,
      selector: { id: "paper-1" },
      extra: {
        provider: { nestedKey: "updated", clearedKey: null },
      },
    };

    const tagUpd: TagUpdateIn = {
      expectedRevision: 1,
      id: "tag-1",
      name: "ml",
      color: null,
    };

    const annCreate: AnnotationCreateIn = {
      requestId: "req-ann-1",
      attachmentId: "att-1",
      type: "highlight",
      page: 1,
      text: "Important quote",
    };

    const annUpd: AnnotationUpdateIn = {
      expectedRevision: 1,
      id: "ann-1",
      page: 2,
      comment: null,
    };

    const annList: AnnotationListIn = {
      attachmentId: "att-1",
      page: 1,
      paging: { limit: 10 },
      budget: { maxBytes: 8192 },
    };

    const refList: ReferenceListIn = {
      selector: { id: "paper-1" },
      page: { limit: 25 },
      budget: { maxBytes: 8192 },
    };

    const paperList: PaperListIn = {
      smartFilterId: "sf-1",
      sort: "relevance",
      scope: { filter: "attention" },
    };

    const sfMove: SmartFilterMoveIn = {
      expectedRevision: 2,
      planToken: "sf-move-tok",
      id: "sf-child",
      parentId: "sf-parent",
    };

    const metaApply: MetadataApplyIn = {
      expectedRevision: 4,
      candidateToken: "cand-tok-1",
      selector: { id: "paper-1" },
      candidate: {
        source: "crossref",
        title: "Verified Candidate",
        similarity: 0.99,
      },
      resetExternalFields: true,
    };

    // Compile-time OpContracts checks for key op signatures.
    type DelContract = OpContracts["paper.delete"];
    const _checkDel: DelContract = {
      in: delIn,
      out: { deletedIds: [], dryRun: true, planToken: "plan-tok-1" } satisfies PaperDeleteOut,
    };
    type AnnListContract = OpContracts["annotation.list"]["out"];
    const _checkAnnList: AnnListContract = {
      data: [] satisfies AnnotationView[],
      total: 0,
    } satisfies PageResultAnnotationView;

    type PaperGetContract = OpContracts["paper.get"]["out"];
    const _paperExtraCheck: Pick<PaperGetContract, "extra" | "fieldSources"> = {
      extra: { key: "val" },
      fieldSources: { title: "user" },
    };

    expect(delIn.dryRun).toBe(true);
    expect(impIn.requestId).toBe("req-imp-1");
    expect(updIn.expectedRevision).toBe(3);
    expect(tagUpd.expectedRevision).toBe(1);
    expect(annCreate.page).toBe(1);
    expect(annUpd.page).toBe(2);
    expect(annList.paging?.limit).toBe(10);
    expect(refList.page?.limit).toBe(25);
    expect(paperList.sort).toBe("relevance");
    expect(sfMove.planToken).toBe("sf-move-tok");
    expect(metaApply.candidateToken).toBe("cand-tok-1");
    expect(_checkDel.out.planToken).toBe("plan-tok-1");
    expect(_checkAnnList.total).toBe(0);
    expect(_paperExtraCheck.extra?.key).toBe("val");
  });
});
