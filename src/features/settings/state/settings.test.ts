import { afterEach, describe, expect, test } from "bun:test";
import { resetOpClient, setOpClientForTests } from "../../../api/client";
import { OpClientError, type OpClient } from "../../../api/ops.gen";
import {
  bumpLibraryScope,
  runLibraryScopedResets,
  runRouteLeaveResets,
} from "../../../shell/libraryScope";
import {
  applySettingsChanges,
  cancelModelDownload,
  clearLlmTestResult,
  deleteSecretSlots,
  downloadModel,
  loadModels,
  loadSettings,
  reindexEmbeddings,
  rotateSecretValue,
  settingsStore,
  testLlmConnection,
  updatePrivacy,
  validateModel,
} from "./settings";

function makeFakeSettingsClient(overrides: Partial<{
  settingGet: OpClient["setting"]["get"];
  settingApply: OpClient["setting"]["apply"];
  privacyGet: OpClient["privacy"]["get"];
  privacySet: OpClient["privacy"]["set"];
  secretRotate: OpClient["secret"]["rotate"];
}>): OpClient {
  const emptyProxy = new Proxy(
    {},
    {
      get() {
        return async () => ({});
      },
    },
  );
  return new Proxy(
    {
      invoke: (async () => ({})) as unknown as OpClient["invoke"],
      subscribeEvents: () => () => {},
      approval: {
        grant: async () => ({ policyRevision: 1 }),
        list: async () => ({ items: [], policyRevision: 1 }),
        revoke: async () => ({ revoked: true, policyRevision: 1 }),
      },
      mcpClient: { list: async () => ({ items: [] }) },
      privacy: {
        get: overrides.privacyGet ?? (async () => ({
          defaultNetworkMode: "offline",
          effectiveMode: "offline",
          configRevision: "cfg-1",
          policyRevision: 7,
          features: {
            scrapeIdentifier: false,
            scrapeTitle: false,
            downloadPdf: false,
            layoutParse: true,
            embedding: true,
            extract: false,
            updateCheck: false,
          },
        })),
        set: overrides.privacySet ?? (async () => ({
          state: {
            defaultNetworkMode: "identifiers_only",
            effectiveMode: "identifiers_only",
            configRevision: "cfg-2",
            policyRevision: 8,
            features: {
              scrapeIdentifier: true,
              scrapeTitle: false,
              downloadPdf: false,
              layoutParse: true,
              embedding: true,
              extract: false,
              updateCheck: false,
            },
          },
        })),
      },
      secret: {
        delete: async () => ({ slot: "", deleted: true }),
        get: async () => ({ slot: "", service: "", backend: "", status: "empty" }),
        list: async () => ({ items: [] }),
        rotate: overrides.secretRotate ?? (async ({ slot }) => ({ slot, status: "configured", token: "tok-123" })),
        set: async () => ({ slot: "", status: "configured" }),
      },
      service: {
        list: async () => ({ items: [] }),
        probe: async () => ({ items: [] }),
      },
      setting: {
        apply: overrides.settingApply ?? (async () => ({
          revision: "cfg-2",
          previousRevision: "cfg-1",
          generation: 2,
          results: {},
          restartRequired: false,
        })),
        get: overrides.settingGet ?? (async () => ({
          revision: "cfg-1",
          generation: 1,
          path: "~/.config/armari/config.toml",
          fileExists: true,
          items: { "ui.theme": "light", "mcp.http_enabled": false },
        })),
        list: async () => ({ revision: "cfg-1", generation: 1, items: [] }),
        reload: async () => ({ revision: "cfg-1", generation: 1, fileExists: true }),
      },
    } as unknown as OpClient,
    {
      get(target, prop) {
        if (prop in target) {
          return Reflect.get(target, prop);
        }
        return emptyProxy;
      },
    },
  );
}

afterEach(() => {
  settingsStore.reset();
  resetOpClient();
});

describe("settings store", () => {
  test("passes expectedRevision on setting.apply and reloads on revisionConflict", async () => {
    let seenExpectedRev: string | undefined;
    let getCalls = 0;
    let shouldConflict = false;

    setOpClientForTests(
      makeFakeSettingsClient({
        settingGet: async () => {
          getCalls += 1;
          return {
            revision: getCalls === 1 ? "rev-a" : "rev-b",
            generation: getCalls,
            path: "~/.config/armari/config.toml",
            fileExists: true,
            items: { "ui.theme": "light" },
          };
        },
        settingApply: async (input) => {
          seenExpectedRev = input.expectedRevision;
          if (shouldConflict) {
            throw new OpClientError({
              code: "revisionConflict",
              message: "stale revision",
              retryable: true,
            });
          }
          return {
            revision: "rev-b",
            previousRevision: "rev-a",
            generation: 2,
            results: {},
            restartRequired: false,
          };
        },
      }),
    );

    await loadSettings();
    expect(settingsStore.get().configRevision).toBe("rev-a");

    const ok = await applySettingsChanges({ "ui.theme": "dark" });
    expect(ok).toBe(true);
    expect(seenExpectedRev).toBe("rev-a");

    shouldConflict = true;
    const ok2 = await applySettingsChanges({ "ui.theme": "light" });
    expect(ok2).toBe(false);
    expect(getCalls).toBeGreaterThanOrEqual(3);
  });

  test("passes expectedConfigRevision and expectedPolicyRevision on privacy.set", async () => {
    let seenCfgRev: string | undefined;
    let seenPolRev: number | null | undefined;
    setOpClientForTests(
      makeFakeSettingsClient({
        privacySet: async (input) => {
          seenCfgRev = input.expectedConfigRevision;
          seenPolRev = input.expectedPolicyRevision;
          return {
            state: {
              defaultNetworkMode: "identifiers_only",
              effectiveMode: "identifiers_only",
              configRevision: "cfg-2",
              policyRevision: 8,
              features: {
                scrapeIdentifier: true,
                scrapeTitle: false,
                downloadPdf: false,
                layoutParse: true,
                embedding: true,
                extract: false,
                updateCheck: false,
              },
            },
          };
        },
      }),
    );

    await loadSettings();
    const ok = await updatePrivacy({ libraryNetworkMode: "identifiers_only" });
    expect(ok).toBe(true);
    expect(seenCfgRev).toBe("cfg-1");
    expect(seenPolRev).toBe(7);
  });

  test("refuses setting.apply when configRevision is absent and clears rotated token", async () => {
    let applyCalled = 0;
    setOpClientForTests(
      makeFakeSettingsClient({
        settingApply: async () => {
          applyCalled += 1;
          return {
            revision: "cfg-2",
            previousRevision: "",
            generation: 2,
            results: {},
            restartRequired: false,
          };
        },
      }),
    );
    settingsStore.update((s) => ({ ...s, configRevision: "", unavailable: false }));
    const blocked = await applySettingsChanges({ "ui.theme": "dark" });
    expect(blocked).toBe(false);
    expect(applyCalled).toBe(0);

    const tok = await rotateSecretValue("mcp_http_token");
    expect(tok).toBe("tok-123");
    expect(settingsStore.get().lastRotatedMcpToken).toBe("tok-123");

    const { clearRotatedMcpToken } = await import("./settings");
    clearRotatedMcpToken();
    expect(settingsStore.get().lastRotatedMcpToken).toBeNull();
  });

  test("manages remote access PATs, derived tokens, OAuth grants, passkeys, and audit logs via op client", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    const {
      clearRotatedMcpToken,
      createOAuthClient,
      createPasskeyBootstrap,
      createPat,
      issueDerivedToken,
      loadRemoteAuth,
      revokeOAuthClient,
      revokePasskey,
      revokeRemoteToken,
      setAuditFilter,
    } = await import("./settings");

    setOpClientForTests({
      token: {
        list: async (input: unknown) => {
          calls.push({ op: "token.list", input });
          return {
            items: [
              {
                id: "tok-pat-1",
                kind: "pat",
                libraryId: "default",
                label: "Desktop Client",
                scopes: ["armari:read", "armari:content"],
                toolAllowlist: [],
                createdAt: 1700000000000,
                expiresAt: Date.now() + 86400_000,
              },
              {
                id: "tok-oa-1",
                kind: "oauth_access",
                libraryId: "default",
                clientId: "claude-desktop",
                familyId: "fam-1",
                resource: "https://armari.example/mcp",
                scopes: ["armari:read"],
                toolAllowlist: [],
                createdAt: 1700000000000,
                expiresAt: Date.now() + 3600_000,
              },
            ],
          };
        },
        create: async (input: unknown) => {
          calls.push({ op: "token.create", input });
          return {
            token: {
              id: "tok-pat-new",
              kind: "pat",
              libraryId: "default",
              scopes: ["armari:read"],
              toolAllowlist: [],
              createdAt: 1700000000000,
              expiresAt: Date.now() + 86400_000,
            },
            plaintext: "armp_secret_once",
          };
        },
        issue: async (input: unknown) => {
          calls.push({ op: "token.issue", input });
          return {
            token: {
              id: "tok-derived-1",
              kind: "pat",
              libraryId: "default",
              parentId: "tok-pat-1",
              scopes: ["armari:read"],
              toolAllowlist: [],
              createdAt: 1700000000000,
              expiresAt: Date.now() + 3600_000,
            },
            plaintext: "armp_short_once",
          };
        },
        revoke: async (input: unknown) => {
          calls.push({ op: "token.revoke", input });
          return { revoked: true, revokedCount: 1 };
        },
      },
      oauthClient: {
        list: async (input: unknown) => {
          calls.push({ op: "oauth-client.list", input });
          return {
            items: [
              {
                clientId: "armcid_seed_1",
                kind: "preregistered",
                name: "Local Companion",
                redirectUris: ["http://127.0.0.1:8787/callback"],
                tokenEndpointAuthMethod: "none",
                grantTypes: ["authorization_code", "refresh_token"],
                responseTypes: ["code"],
                scopes: ["armari:read", "armari:content"],
                createdAt: 1700000000000,
                updatedAt: 1700000000000,
              },
            ],
          };
        },
        create: async (input: unknown) => {
          calls.push({ op: "oauth-client.create", input });
          const req = input as { confidential?: boolean; name: string; redirectUris: string[] };
          return {
            client: {
              clientId: "armcid_new_1",
              kind: "preregistered",
              name: req.name,
              redirectUris: req.redirectUris,
              tokenEndpointAuthMethod: req.confidential ? "client_secret_post" : "none",
              grantTypes: ["authorization_code", "refresh_token"],
              responseTypes: ["code"],
              scopes: ["armari:read", "armari:content"],
              createdAt: 1700000000000,
              updatedAt: 1700000000000,
            },
            clientSecret: req.confidential ? "armcs_secret_once" : undefined,
          };
        },
        revoke: async (input: unknown) => {
          calls.push({ op: "oauth-client.revoke", input });
          return { clientId: (input as { clientId: string }).clientId, revoked: true };
        },
      },
      passkey: {
        list: async (input: unknown) => {
          calls.push({ op: "passkey.list", input });
          return {
            items: [
              {
                id: "pk-1",
                credentialId: "cred-abc",
                label: "MacBook Pro",
                createdAt: 1700000000000,
              },
            ],
          };
        },
        bootstrap: async (input: unknown) => {
          calls.push({ op: "passkey.bootstrap", input });
          return {
            link: { id: "bl-1", label: "iPad", createdAt: 1700000000000, expiresAt: Date.now() + 900_000 },
            token: "armb_once",
            path: "/auth/bootstrap?token=armb_once",
          };
        },
        revoke: async (input: unknown) => {
          calls.push({ op: "passkey.revoke", input });
          return { passkeyId: "pk-1", revoked: true };
        },
      },
      audit: {
        list: async (input: unknown) => {
          calls.push({ op: "audit.list", input });
          return {
            items: [
              {
                id: "aud-1",
                createdAt: 1700000000000,
                opName: "paper.search",
                outcomeCode: "ok",
                durationMs: 12,
                tokenId: "tok-pat-1",
              },
            ],
          };
        },
      },
    } as unknown as OpClient);

    await loadRemoteAuth();
    expect(settingsStore.get().tokens).toHaveLength(2);
    expect(settingsStore.get().oauthClients).toHaveLength(1);
    expect(settingsStore.get().passkeys).toHaveLength(1);
    expect(settingsStore.get().auditLogs).toHaveLength(1);

    expect(
      await createOAuthClient({
        name: "Confidential App",
        redirectUris: ["https://app.example.com/cb"],
        confidential: true,
        scopes: ["armari:read"],
      }),
    ).toBe(true);
    expect(settingsStore.get().lastCreatedOAuthSecret?.secret).toBe("armcs_secret_once");
    expect(settingsStore.get().lastCreatedOAuthSecret?.clientId).toBe("armcid_new_1");

    await revokeOAuthClient("armcid_new_1");
    expect(
      calls.some(
        (c) =>
          c.op === "oauth-client.revoke" &&
          (c.input as { clientId?: string }).clientId === "armcid_new_1",
      ),
    ).toBe(true);

    expect(await createPat({ label: "Remote", scopes: ["armari:read"], ttlDays: 30 })).toBe(true);
    expect(settingsStore.get().lastCreatedPatPlaintext).toBe("armp_secret_once");

    expect(await issueDerivedToken({ parentTokenId: "tok-pat-1", ttlSeconds: 3600 })).toBe(true);
    expect(settingsStore.get().lastCreatedPatPlaintext).toBe("armp_short_once");

    await revokeRemoteToken({ familyId: "fam-1" });
    expect(calls.some((c) => c.op === "token.revoke" && (c.input as { familyId?: string }).familyId === "fam-1")).toBe(true);

    expect(await createPasskeyBootstrap({ label: "iPad", ttlSeconds: 900 })).toBe(true);
    expect(settingsStore.get().lastBootstrapLink?.path).toBe("/auth/bootstrap?token=armb_once");

    await revokePasskey("pk-1");
    expect(calls.some((c) => c.op === "passkey.revoke")).toBe(true);

    setAuditFilter("failed");
    await Promise.resolve();
    expect(calls.some((c) => c.op === "audit.list" && (c.input as { authFailed?: boolean }).authFailed === true)).toBe(true);

    clearRotatedMcpToken();
    expect(settingsStore.get().lastCreatedPatPlaintext).toBeNull();
    expect(settingsStore.get().lastCreatedOAuthSecret).toBeNull();
    expect(settingsStore.get().lastBootstrapLink).toBeNull();
  });

  test("previews (dryRun) and saves headless/remote listener settings with expectedRevision and restartRequired", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    let failApply = false;
    settingsStore.update((s) => ({
      ...s,
      unavailable: false,
      error: null,
      configRevision: "rev-remote-1",
      restartRequired: false,
      remoteListenerDryRun: null,
      remoteListenerError: null,
    }));

    setOpClientForTests({
      setting: {
        get: async () => ({
          revision: "rev-remote-2",
          generation: 2,
          fileExists: true,
          higherVersion: false,
          warnings: [],
          sectionErrors: {},
          items: {
            "remote.enabled": true,
            "remote.listen": "127.0.0.1:8443",
            "remote.public_url": "https://armari.example.com",
            "remote.trusted_proxies": ["127.0.0.1/32"],
            "remote.web_ui_enabled": true,
          },
        }),
        apply: async (input: Record<string, unknown>) => {
          calls.push({ op: "setting.apply", input });
          if (failApply) {
            throw new OpClientError({
              code: "invalidArgument",
              message: "remote.enabled requires TLS or trusted_proxies",
              retryable: false,
            });
          }
          if (input.dryRun) {
            return {
              revision: "rev-remote-1",
              generation: 1,
              results: {},
              warnings: [],
              restartRequired: true,
              dryRun: true,
              changes: [
                {
                  kind: "update",
                  target: "remote.enabled",
                  detail: "apply setting change (reload=restart)",
                },
              ],
            };
          }
          return {
            revision: "rev-remote-2",
            previousRevision: "rev-remote-1",
            generation: 2,
            results: {},
            warnings: [],
            restartRequired: true,
          };
        },
      },
      privacy: { get: async () => ({ defaultNetworkMode: "offline", effectiveMode: "offline", features: {} }) },
      approval: { list: async () => ({ items: [] }) },
      service: { list: async () => ({ items: [] }) },
      mcpClient: { list: async () => ({ items: [] }) },
      secret: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);

    const { applySettingsChanges: applyWithOpts, clearRestartRequiredBanner } = await import("./settings");

    expect(
      await applyWithOpts(
        {
          "remote.enabled": true,
          "remote.listen": "127.0.0.1:8443",
          "remote.public_url": "https://armari.example.com",
          "remote.trusted_proxies": ["127.0.0.1/32"],
          "remote.web_ui_enabled": true,
        },
        { dryRun: true, trackRemoteListener: true },
      ),
    ).toBe(true);
    expect(settingsStore.get().remoteListenerDryRun?.changes).toHaveLength(1);
    expect(settingsStore.get().restartRequired).toBe(false);

    expect(
      await applyWithOpts(
        {
          "remote.enabled": true,
          "remote.listen": "127.0.0.1:8443",
          "remote.public_url": "https://armari.example.com",
          "remote.trusted_proxies": ["127.0.0.1/32"],
          "remote.web_ui_enabled": true,
        },
        { dryRun: false, trackRemoteListener: true, successToast: "Saved" },
      ),
    ).toBe(true);
    expect(settingsStore.get().configRevision).toBe("rev-remote-2");
    expect(settingsStore.get().restartRequired).toBe(true);
    expect(settingsStore.get().remoteListenerDryRun).toBeNull();
    expect(settingsStore.get().configItems["remote.listen"]).toBe("127.0.0.1:8443");

    failApply = true;
    expect(
      await applyWithOpts({ "remote.enabled": true }, { dryRun: true, trackRemoteListener: true }),
    ).toBe(false);
    expect(settingsStore.get().remoteListenerError).toContain("TLS or trusted_proxies");

    clearRestartRequiredBanner();
    expect(settingsStore.get().restartRequired).toBe(false);
    expect(calls.some((c) => c.op === "setting.apply")).toBe(true);

    // Non-unavailable sub-request read error is surfaced rather than swallowed.
    setOpClientForTests({
      setting: {
        get: async () => ({
          revision: "rev-remote-3",
          generation: 3,
          fileExists: true,
          higherVersion: false,
          warnings: [],
          sectionErrors: {},
          items: {},
        }),
      },
      privacy: {
        get: async () => {
          throw new OpClientError({ code: "policyDenied", message: "privacy forbidden", retryable: false });
        },
      },
      approval: { list: async () => ({ items: [] }) },
      service: { list: async () => ({ items: [] }) },
      mcpClient: { list: async () => ({ items: [] }) },
      secret: { list: async () => ({ items: [] }) },
    } as unknown as OpClient);
    await loadSettings();
    expect(settingsStore.get().unavailable).toBe(false);
    expect(settingsStore.get().error).toContain("Not allowed by the current settings or access policy.");
  });

  test("loadModels, download, cancel, validate, reindex, and llm.test update store and clear stale status on service save", async () => {
    const calls: Array<{ op: string; input: unknown }> = [];
    let currentProfile = "fast";
    let qualityInstalled = false;

    setOpClientForTests({
      setting: {
        get: async () => ({
          revision: "rev-ai-1",
          generation: 1,
          fileExists: true,
          higherVersion: false,
          warnings: [],
          sectionErrors: {},
          items: {
            "services.embedding.provider": "builtin",
            "services.embedding.profile": currentProfile,
          },
        }),
        apply: async (input: { changes?: Record<string, unknown>; expectedRevision?: string }) => {
          calls.push({ op: "setting.apply", input });
          const nextProf = input.changes?.["services.embedding.profile"];
          if (typeof nextProf === "string") {
            currentProfile = nextProf;
          }
          return {
            revision: "rev-ai-2",
            previousRevision: input.expectedRevision,
            generation: 2,
            results: {},
            restartRequired: false,
          };
        },
      },
      privacy: {
        get: async () => ({
          defaultNetworkMode: "unrestricted",
          effectiveMode: "unrestricted",
          configRevision: "rev-ai-1",
          policyRevision: 1,
          features: {
            scrapeIdentifier: true,
            scrapeTitle: true,
            downloadPdf: true,
            layoutParse: true,
            embedding: true,
            extract: true,
            updateCheck: true,
          },
        }),
      },
      approval: { list: async () => ({ items: [] }) },
      service: { list: async () => ({ items: [] }), probe: async () => ({ items: [] }) },
      mcpClient: { list: async () => ({ items: [] }) },
      secret: {
        list: async () => ({ items: [] }),
        delete: async (input: { slot: string }) => {
          calls.push({ op: "secret.delete", input });
          return { slot: input.slot, deleted: true };
        },
      },
      model: {
        list: async () => {
          calls.push({ op: "model.list", input: {} });
          return {
            models: [
              {
                id: "minishlab/potion-multilingual-128M",
                profile: "fast",
                kind: "embedding",
                dimension: 256,
                totalBytes: 530_977_962,
                installed: true,
                verified: true,
              },
              {
                id: "intfloat/multilingual-e5-small",
                profile: "quality",
                kind: "embedding",
                dimension: 384,
                totalBytes: 487_352_520,
                installed: qualityInstalled,
                verified: qualityInstalled,
                download: qualityInstalled
                  ? undefined
                  : {
                      state: "downloading",
                      bytesDone: 100_000_000,
                      bytesTotal: 487_352_520,
                    },
              },
            ],
            embeddingIndex: {
              activeModelId: "builtin:minishlab/potion-multilingual-128M",
              targetModelId: `builtin:${currentProfile === "quality" ? "intfloat/multilingual-e5-small" : "minishlab/potion-multilingual-128M"}`,
              configuredModelId: "builtin:minishlab/potion-multilingual-128M",
              configuredModelInstalled: true,
              reindexing: false,
              needsReindex: currentProfile !== "fast",
              totalChunks: 120,
              indexedTargetChunks: currentProfile === "fast" ? 120 : 0,
              progressPercent: currentProfile === "fast" ? 100 : 0,
              pendingEmbedJobs: 0,
              skippedEmbedJobs: 0,
            },
            llmCatalog: {
              providers: [
                {
                  id: "openai-compatible",
                  defaultBaseUrl: "",
                  defaultModel: "",
                  requiresApiKey: true,
                  supportsApi: true,
                },
              ],
              presets: [
                {
                  id: "opencodego",
                  defaultBaseUrl: "https://opencode.ai/zen/go/v1",
                  defaultModel: "deepseek-v4.1-flash",
                  knownModels: ["deepseek-v4.1-flash", "glm-5.3"],
                  requiresApiKey: true,
                },
              ],
            },
          };
        },
        download: async (input: { model: string; consent: boolean; force?: boolean }) => {
          calls.push({ op: "model.download", input });
          return {
            model: input.model,
            state: "checking",
            totalBytes: 487_352_520,
            downloading: true,
          };
        },
        cancel: async (input: { model: string }) => {
          calls.push({ op: "model.cancel", input });
          return { model: input.model, canceled: true };
        },
        validate: async (input: { model: string; full?: boolean }) => {
          calls.push({ op: "model.validate", input });
          return {
            model: input.model,
            installed: true,
            verified: true,
            verifiedFiles: 3,
            expectedFiles: 3,
          };
        },
        reindex: async (input: Record<string, unknown>) => {
          calls.push({ op: "model.reindex", input });
          return {
            enqueued: true,
            targetModelId: "builtin:intfloat/multilingual-e5-small",
            pendingEmbedJobs: 120,
          };
        },
      },
      llm: {
        test: async (input: { provider?: string; preset?: string; api?: string; baseUrl?: string; model?: string }) => {
          calls.push({ op: "llm.test", input });
          return {
            ok: true,
            provider: input.provider || "openai-compatible",
            preset: input.preset || "opencodego",
            model: input.model || "glm-5.3",
            baseUrl: input.baseUrl || "https://opencode.ai/zen/go/v1",
            loopback: false,
            approved: true,
            hasSecret: true,
            statusCode: 200,
            latencyMs: 38,
          };
        },
      },
    } as unknown as OpClient);

    await loadSettings();
    expect(settingsStore.get().models).toHaveLength(2);
    expect(settingsStore.get().embeddingIndex?.needsReindex).toBe(false);
    expect(settingsStore.get().llmCatalog?.providers).toHaveLength(1);

    // Pending download action stays pending while downloading, clears on cancel.
    expect(
      await downloadModel("quality", true, false, {
        model: "intfloat/multilingual-e5-small",
        applyChanges: { "services.embedding.profile": "quality" },
      }),
    ).toBe(true);
    expect(settingsStore.get().pendingDownloadAction?.model).toBe("intfloat/multilingual-e5-small");
    expect(calls.some((c) => c.op === "setting.apply")).toBe(false);

    expect(await cancelModelDownload("quality")).toBe(true);
    expect(settingsStore.get().pendingDownloadAction).toBeNull();

    // Pending download action auto-applies only after loadModels sees installed && verified.
    expect(
      await downloadModel("intfloat/multilingual-e5-small", true, false, {
        model: "intfloat/multilingual-e5-small",
        applyChanges: { "services.embedding.profile": "quality" },
      }),
    ).toBe(true);
    expect(calls.some((c) => c.op === "setting.apply")).toBe(false);
    qualityInstalled = true;
    await loadModels();
    expect(settingsStore.get().pendingDownloadAction).toBeNull();
    expect(
      calls.some(
        (c) =>
          c.op === "setting.apply" &&
          (c.input as { changes?: Record<string, unknown> }).changes?.["services.embedding.profile"] === "quality",
      ),
    ).toBe(true);

    const verifyRes = await validateModel("fast", true);
    expect(verifyRes?.verified).toBe(true);
    expect(await reindexEmbeddings()).toBe(true);
    await deleteSecretSlots(["openai_api_key", "llm_api_key"]);
    expect(calls.filter((c) => c.op === "secret.delete").map((c) => (c.input as { slot: string }).slot)).toEqual([
      "openai_api_key",
      "llm_api_key",
    ]);

    const testRes = await testLlmConnection({
      provider: "openai-compatible",
      preset: "opencodego",
      model: "glm-5.3",
    });
    expect(testRes?.ok).toBe(true);
    expect(settingsStore.get().llmTesting).toBe(false);
    expect(settingsStore.get().llmTestResult?.latencyMs).toBe(38);

    // Pre-populate serviceStatuses and apply a services.* setting -> both stale caches clear.
    settingsStore.update((s) => ({
      ...s,
      serviceStatuses: [{
        service: "llm",
        url: "https://opencode.ai",
        loopback: false,
        confirmed: true,
        enabled: true,
        available: true,
        checked_at: 1,
        generation: 1,
      }],
    }));
    expect(
      await applySettingsChanges({
        "services.embedding.provider": "builtin",
        "services.embedding.profile": "quality",
        "services.embedding.model": "",
        "services.embedding.dim": 0,
        "services.embedding.preset": "",
      }),
    ).toBe(true);
    expect(settingsStore.get().serviceStatuses).toEqual([]);
    expect(settingsStore.get().llmTestResult).toBeNull();
    expect(settingsStore.get().embeddingIndex?.needsReindex).toBe(true);

    await loadModels();
    clearLlmTestResult();
    expect(calls.map((c) => c.op)).toContain("model.download");
    expect(calls.map((c) => c.op)).toContain("model.cancel");
    expect(calls.map((c) => c.op)).toContain("model.validate");
    expect(calls.map((c) => c.op)).toContain("model.reindex");
    expect(calls.map((c) => c.op)).toContain("llm.test");
  });

  test("late plaintext credential RPC responses are discarded after leaving settings or switching libraries", async () => {
    const {
      clearRotatedMcpToken,
      createOAuthClient,
      createPasskeyBootstrap,
      createPat,
      issueDerivedToken,
      rotateSecretValue,
    } = await import("./settings");

    let releasePat!: () => void;
    let releaseDerived!: () => void;
    let releaseOAuth!: () => void;
    let releaseBootstrap!: () => void;
    let releaseRotate!: () => void;

    setOpClientForTests({
      token: {
        list: async () => ({ items: [] }),
        create: async () => {
          await new Promise<void>((r) => {
            releasePat = r;
          });
          return {
            token: {
              id: "tok-1",
              kind: "pat",
              libraryId: "default",
              scopes: ["armari:read"],
              toolAllowlist: [],
              createdAt: 1,
              expiresAt: 2,
            },
            plaintext: "armp_late_pat",
          };
        },
        issue: async () => {
          await new Promise<void>((r) => {
            releaseDerived = r;
          });
          return {
            token: {
              id: "tok-2",
              kind: "pat",
              libraryId: "default",
              scopes: ["armari:read"],
              toolAllowlist: [],
              createdAt: 1,
              expiresAt: 2,
            },
            plaintext: "armp_late_derived",
          };
        },
      },
      oauthClient: {
        list: async () => ({ items: [] }),
        create: async () => {
          await new Promise<void>((r) => {
            releaseOAuth = r;
          });
          return {
            client: {
              clientId: "armcid_late",
              kind: "preregistered",
              name: "Late OAuth",
              redirectUris: ["http://127.0.0.1/cb"],
              tokenEndpointAuthMethod: "client_secret_post",
              grantTypes: ["authorization_code"],
              responseTypes: ["code"],
              scopes: ["armari:read"],
              createdAt: 1,
              updatedAt: 1,
            },
            clientSecret: "armcs_late_secret",
          };
        },
      },
      passkey: {
        list: async () => ({ items: [] }),
        bootstrap: async () => {
          await new Promise<void>((r) => {
            releaseBootstrap = r;
          });
          return {
            link: { id: "bl-late", label: "Late", createdAt: 1, expiresAt: 2 },
            token: "armb_late_token",
            path: "/auth/bootstrap?token=armb_late_token",
          };
        },
      },
      audit: { list: async () => ({ items: [] }) },
      secret: {
        rotate: async () => {
          await new Promise<void>((r) => {
            releaseRotate = r;
          });
          return { token: "tok_late_mcp" };
        },
      },
    } as unknown as OpClient);

    // Ensure all credential fields start null so clearRotatedMcpToken() previously early-returned.
    clearRotatedMcpToken();
    expect(settingsStore.get().lastCreatedPatPlaintext).toBeNull();
    expect(settingsStore.get().lastCreatedOAuthSecret).toBeNull();
    expect(settingsStore.get().lastBootstrapLink).toBeNull();
    expect(settingsStore.get().lastRotatedMcpToken).toBeNull();

    const pPat = createPat({ label: "Late", scopes: ["armari:read"], ttlDays: 7 });
    const pDerived = issueDerivedToken({ parentTokenId: "tok-0", ttlSeconds: 600 });
    const pOAuth = createOAuthClient({
      name: "Late OAuth",
      redirectUris: ["http://127.0.0.1/cb"],
      confidential: true,
    });
    const pBootstrap = createPasskeyBootstrap({ label: "Late", ttlSeconds: 600 });
    const pRotate = rotateSecretValue("mcp_http_token");

    // Leave Settings route while all credential fields are still null.
    runRouteLeaveResets("settings");

    releasePat();
    releaseDerived();
    releaseOAuth();
    releaseBootstrap();
    releaseRotate();

    expect(await pPat).toBe(false);
    expect(await pDerived).toBe(false);
    expect(await pOAuth).toBe(false);
    expect(await pBootstrap).toBe(false);
    expect(await pRotate).toBeUndefined();

    expect(settingsStore.get().lastCreatedPatPlaintext).toBeNull();
    expect(settingsStore.get().lastCreatedOAuthSecret).toBeNull();
    expect(settingsStore.get().lastBootstrapLink).toBeNull();
    expect(settingsStore.get().lastRotatedMcpToken).toBeNull();

    // Also verify library switch discards late credential responses.
    const pPatSwitch = createPat({ label: "Switch", scopes: ["armari:read"], ttlDays: 7 });
    bumpLibraryScope();
    await runLibraryScopedResets();
    releasePat();
    expect(await pPatSwitch).toBe(false);
    expect(settingsStore.get().lastCreatedPatPlaintext).toBeNull();
  });

  test("serializes concurrent applySettingsChanges writes so configRevision stays sequential", async () => {
    let curRev = "rev-1";
    const seenExpectedRevs: string[] = [];
    let releaseFirstApply: () => void = () => {};
    let applyCount = 0;

    setOpClientForTests(
      makeFakeSettingsClient({
        settingGet: async () => ({
          revision: curRev,
          generation: applyCount + 1,
          path: "~/.config/armari/config.toml",
          fileExists: true,
          items: { "ui.theme": "system" },
        }),
        settingApply: async (input) => {
          applyCount += 1;
          seenExpectedRevs.push(input.expectedRevision ?? "");
          if (input.expectedRevision !== curRev) {
            throw new OpClientError({
              code: "revisionConflict",
              message: "stale revision",
              retryable: true,
            });
          }
          if (applyCount === 1) {
            await new Promise<void>((r) => {
              releaseFirstApply = r;
            });
          }
          const prev = curRev;
          curRev = `rev-${applyCount + 1}`;
          return {
            revision: curRev,
            previousRevision: prev,
            generation: applyCount + 1,
            results: {},
            restartRequired: false,
          };
        },
      }),
    );

    await loadSettings();
    const p1 = applySettingsChanges({ "ui.theme": "light" });
    const p2 = applySettingsChanges({ "ui.theme": "dark" });
    await Promise.resolve();
    releaseFirstApply();
    const [ok1, ok2] = await Promise.all([p1, p2]);
    expect(ok1).toBe(true);
    expect(ok2).toBe(true);
    expect(seenExpectedRevs).toEqual(["rev-1", "rev-2"]);
  });
});
