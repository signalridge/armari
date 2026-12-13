import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { describe, expect, test } from "bun:test";
import { isLocalOnlyOpError } from "../api/client";
import { OpClientError } from "../api/ops.gen";
import { messagesIn } from "../locales";
import { sanitizePaperText } from "./sanitizer";
import {
  formatCreatorList,
  formatCreatorName,
  toSentenceCaseTitle,
} from "./creators";
import {
  formatDegradedSearchReason,
  formatJobKindLabel,
  formatJobMessageLabel,
  formatLibraryDisplayName,
  formatProviderDisplayName,
  formatServiceKindLabel,
} from "../i18n/i18n";
import { formatVenueBadge } from "./venue";

describe("shared creator, venue, sanitizer, and display-label formatters", () => {
  test("formatCreatorName matches Go FormatCreatorName across all shared creator_vectors.json cases", () => {
    const vectorsPath = resolve(
      import.meta.dir,
      "../../internal/domain/model/testdata/creator_vectors.json",
    );
    const vectors = JSON.parse(readFileSync(vectorsPath, "utf8")) as Array<{
      name: string;
      family: string;
      given: string;
      literal: string;
      want: string;
    }>;
    expect(vectors.length).toBeGreaterThanOrEqual(20);
    for (const tc of vectors) {
      expect(
        formatCreatorName({
          family: tc.family,
          given: tc.given,
          literal: tc.literal,
        }),
      ).toBe(tc.want);
    }
  });

  test("formatCreatorList joins creators and supports truncation metadata", () => {
    const creators = [
      { family: "林", given: "知远" },
      { family: "佐藤", given: "健太" },
      { family: "Weber", given: "Katharina" },
    ];
    expect(formatCreatorList(creators)).toBe("林知远, 佐藤健太, Katharina Weber");
    expect(formatCreatorList([])).toBe("");
  });

  test("toSentenceCaseTitle converts shouting ALL-CAPS academic titles cleanly", () => {
    expect(
      toSentenceCaseTitle("THE PRIMES CONTAIN ARBITRARILY LONG ARITHMETIC PROGRESSIONS"),
    ).toBe("The primes contain arbitrarily long arithmetic progressions");
  });

  test("formatVenueBadge strips arXiv preprint boilerplate while preserving full tooltip", () => {
    const arxiv = formatVenueBadge("arXiv preprint arXiv:2005.11401", "", 2020);
    expect(arxiv.text).toBe("arXiv 2020");
    expect(arxiv.tooltip).toBe("arXiv preprint arXiv:2005.11401 · 2020");

    const conf = formatVenueBadge("Advances in Neural Information Processing Systems", "NeurIPS", 2017);
    expect(conf.text).toBe("NeurIPS 2017");
    expect(conf.tooltip).toBe("Advances in Neural Information Processing Systems · 2017");

    // Do not append duplicate year when venue or venueShort already embeds the year.
    const dup = formatVenueBadge("NeurIPS 2022", "", 2022);
    expect(dup.text).toBe("NeurIPS 2022");
    expect(dup.tooltip).toBe("NeurIPS 2022");
  });

  test("sanitizePaperText strips PDF soft-hyphens and control characters while preserving newlines and math", () => {
    expect(sanitizePaperText("transduc\u00ADtion\u0002 model\nfor n<k and m>2")).toBe(
      "transduction model\nfor n<k and m>2",
    );
  });

  test("formatLibraryDisplayName hides raw UUIDs and default sentinel behind localized label", () => {
    const en = messagesIn("en");
    const ja = messagesIn("ja");
    const de = messagesIn("de");
    expect(formatLibraryDisplayName("", en)).toBe("Default Library");
    expect(formatLibraryDisplayName("default", en)).toBe("Default Library");
    expect(formatLibraryDisplayName("01a24a7d-b654-7480-b4ae-d6a7ae875a7e", ja)).toBe("デフォルトライブラリ");
    expect(formatLibraryDisplayName("01a24a7d-b654-7480-b4ae-d6a7ae875a7e", de)).toBe("Standardbibliothek");
    expect(formatLibraryDisplayName("My Research Vault", en)).toBe("My Research Vault");
  });

  test("formatProviderDisplayName, formatJobKindLabel, formatServiceKindLabel, and formatDegradedSearchReason localize internal IDs", () => {
    const en = messagesIn("en");
    const de = messagesIn("de");
    const ja = messagesIn("ja");

    expect(formatProviderDisplayName("arxiv")).toBe("arXiv");
    expect(formatProviderDisplayName("openalex")).toBe("OpenAlex");
    expect(formatProviderDisplayName("semanticscholar")).toBe("Semantic Scholar");
    expect(formatProviderDisplayName("crossref")).toBe("Crossref");

    expect(formatJobKindLabel("parse.builtin", en)).not.toBe("parse.builtin");
    expect(formatServiceKindLabel("llm", en)).toBe("LLM");
    expect(formatServiceKindLabel("embedding", de)).toBe("Embedding");

    expect(formatDegradedSearchReason("未配置 embedding 服务，已退化为关键词检索", en)).toBe(
      en.searchSemanticDegraded(),
    );
    expect(formatDegradedSearchReason("未配置 embedding 服务，已退化为关键词检索", ja)).toBe(
      ja.searchSemanticDegraded(),
    );

    const zh = messagesIn("zh-Hans");
    expect(
      formatDegradedSearchReason(
        "built-in model minishlab/potion-multilingual-128M is not installed locally",
        zh,
      ),
    ).not.toContain("is not installed locally");
    expect(
      formatDegradedSearchReason(
        "built-in model minishlab/potion-multilingual-128M failed integrity verification",
        ja,
      ),
    ).not.toContain("failed integrity verification");
    expect(formatDegradedSearchReason("正在为新模型建立索引，已完成 42%", en)).toContain("42%");
    expect(formatDegradedSearchReason("正在为新模型建立索引，已完成 42%", en)).not.toContain("正在");
    expect(formatDegradedSearchReason("正在为新模型建立索引，已完成 42%", ja)).toContain("42%");
    expect(formatDegradedSearchReason("正在为新模型建立索引，已完成 42%", ja)).not.toContain("正在");

    const wrappedPrivacyErr =
      'modelstore: download unavailable: request model.safetensors: Get "https://huggingface.co/minishlab/potion-multilingual-128M/resolve/abc/model.safetensors": privacy: network mode is offline (kind=model_download, host=huggingface.co)';
    expect(formatJobMessageLabel(wrappedPrivacyErr, en)).toBe(en.fetchPdfReasonPrivacy());
    expect(formatJobMessageLabel(wrappedPrivacyErr, zh)).toBe(zh.fetchPdfReasonPrivacy());
    expect(
      formatJobMessageLabel("modelstore: model not installed: minishlab/potion-multilingual-128M", zh),
    ).not.toContain("modelstore:");
  });

  test("formatJobMessageLabel explains sync blocked by network mode and a missing WebDAV base folder", () => {
    const blocked =
      "privacy: network mode is no_upstream (kind=sync, host=dav.example.com): sync over https needs network mode identifiers_only";
    const missing =
      'sync: remote base folder is missing on the server: "/dav/armari"; create it on the server or change the remote URL';
    for (const loc of ["en", "zh-Hans", "zh-Hant", "ja", "de"] as const) {
      const m = messagesIn(loc);
      expect(formatJobMessageLabel(blocked, m)).toBe(m.jobSyncBlockedByMode("no_upstream"));
      expect(formatJobMessageLabel(blocked, m)).toContain("no_upstream");
      expect(formatJobMessageLabel(missing, m)).toBe(m.jobSyncBaseFolderMissing("/dav/armari"));
      expect(formatJobMessageLabel(missing, m)).toContain("/dav/armari");
    }
  });

  test("formatJobMessageLabel explains an unverifiable WebDAV server certificate", () => {
    const raw = "sync: server TLS certificate cannot be verified: x509: certificate signed by unknown authority";
    for (const loc of ["en", "zh-Hans", "zh-Hant", "ja", "de"] as const) {
      const m = messagesIn(loc);
      const reason = "x509: certificate signed by unknown authority";
      expect(formatJobMessageLabel(raw, m)).toBe(m.jobSyncCertUntrusted(reason));
      expect(formatJobMessageLabel(raw, m)).toContain(reason);
    }
  });

  test("formatJobMessageLabel and formatDegradedSearchReason localize all Go/modelstore/search errors and strip local paths across all 5 locales", () => {
    const catalogs = [
      { tag: "en", m: messagesIn("en") },
      { tag: "de", m: messagesIn("de") },
      { tag: "ja", m: messagesIn("ja") },
      { tag: "zh-Hans", m: messagesIn("zh-Hans") },
      { tag: "zh-Hant", m: messagesIn("zh-Hant") },
    ];

    const verifyWithPath =
      "modelstore: verification failed: cache path is not a regular directory: /Users/alice/Library/Application Support/armari/models/cache/minishlab--potion-multilingual-128M";
    const lockWithPath =
      "acquire process lock /Users/alice/Library/Application Support/armari/models/locks/minishlab--potion.lock: permission denied";
    const winPathErr =
      "open C:\\Users\\alice\\AppData\\Local\\armari\\models\\model.toml: access is denied";
    const degradedSemDisabled = "语义检索已禁用";
    const degradedRerank = "rerank 服务不可用，已回退为混合检索排序: HTTP 502 Bad Gateway";
    const degradedVecPath =
      "向量索引加载失败，已退化为关键词检索: open /Users/alice/Documents/armari/index.bin: no such file";
    const degradedSourceUnindexed = "源论文尚未生成向量索引";

    for (const { tag, m } of catalogs) {
      // 1. modelstore verification failed + local path never leaks modelstore: or /Users/
      const vJob = formatJobMessageLabel(verifyWithPath, m);
      const vSearch = formatDegradedSearchReason(verifyWithPath, m);
      expect(vJob).toBe(m.searchModelVerifyFailed());
      expect(vSearch).toBe(m.searchModelVerifyFailed());
      expect(vJob).not.toContain("modelstore:");
      expect(vJob).not.toContain("/Users/");

      // 2. Remaining modelstore/embed/worker skip strings never leak raw Go errors or paths
      for (const raw of [
        "modelstore: unsupported model: custom/unknown",
        "modelstore: download unavailable: outbound HTTP client is not available",
        "modelstore: provider unavailable: https://huggingface.co/model returned HTTP 503",
        "modelstore: operation interrupted: context canceled",
        "JobCancelError: permanent: embed: builtin embedder is closed",
        "LLM provider not configured",
        "no external layout parser (mineru/docling) available",
        "grobid service unavailable",
        "private paper cannot trigger external scrape",
        "parse: non-loopback service URL requires user confirmation: host \"api.example.com\" is not loopback",
        lockWithPath,
        winPathErr,
      ]) {
        const out = formatJobMessageLabel(raw, m);
        expect(out).not.toBe(raw);
        expect(out).not.toContain("modelstore:");
        expect(out).not.toContain("/Users/");
        expect(out).not.toContain("C:\\Users\\");
        expect(out).not.toContain("JobCancelError");
      }

      // 3. Hardcoded Chinese search degradation strings are localized in all 5 locales and strip paths/HTTP details
      const semOut = formatDegradedSearchReason(degradedSemDisabled, m);
      const rrOut = formatDegradedSearchReason(degradedRerank, m);
      const vecOut = formatDegradedSearchReason(degradedVecPath, m);
      const srcOut = formatDegradedSearchReason(degradedSourceUnindexed, m);
      expect(rrOut).not.toContain("HTTP 502");
      expect(vecOut).not.toContain("/Users/");
      if (tag === "en" || tag === "de") {
        expect(semOut).not.toBe(degradedSemDisabled);
        expect(semOut).not.toMatch(/[\u4e00-\u9fff]/);
        expect(rrOut).not.toMatch(/[\u4e00-\u9fff]/);
        expect(srcOut).not.toMatch(/[\u4e00-\u9fff]/);
      } else if (tag === "ja") {
        expect(semOut).toBe(m.searchSemanticDisabled());
        expect(semOut).not.toContain("已禁用");
        expect(rrOut).not.toContain("服务不可用");
        expect(srcOut).not.toContain("尚未生成");
      }
    }
  });

  test("isLocalOnlyOpError detects policyDenied local-only operation rejections", () => {
    const err = new OpClientError({
      code: "policyDenied",
      message: 'operation "token.list" is local-only',
      retryable: false,
    });
    expect(isLocalOnlyOpError(err)).toBe(true);
    expect(
      isLocalOnlyOpError(
        new OpClientError({ code: "invalidArgument", message: "bad input", retryable: false }),
      ),
    ).toBe(false);
  });

  test("ICU plurals for mcpStatusConnected, exportCountSummary, and importConfirmCountBtn avoid (s) and abbreviations", () => {
    const en = messagesIn("en");
    const de = messagesIn("de");
    expect(en.mcpStatusConnected(1)).toBe("MCP · 1 configuration");
    expect(en.mcpStatusConnected(7)).toBe("MCP · 7 configurations");
    expect(de.mcpStatusConnected(1)).toBe("MCP · 1 Konfiguration");
    expect(de.mcpStatusConnected(7)).toBe("MCP · 7 Konfigurationen");
    expect(en.exportCountSummary(1)).toBe("1 item");
    expect(en.exportCountSummary(3)).toBe("3 items");
    expect(en.importConfirmCountBtn(1)).toBe("Import 1 item");
    expect(en.importConfirmCountBtn(4)).toBe("Import 4 items");
  });
});
