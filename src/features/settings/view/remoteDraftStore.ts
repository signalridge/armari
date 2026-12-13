import { createStore } from "../../../ui/store";

export const AVAILABLE_REMOTE_SCOPES = ["armari:read", "armari:content"] as const;

export interface RemoteDraftState {
  showCreatePatForm: boolean;
  patLabelDraft: string;
  patTtlDaysDraft: string;
  patScopesDraft: string[];
  patAllowlistDraft: string;

  deriveParentId: string | null;
  deriveLabelDraft: string;
  deriveTtlSecondsDraft: string;

  showBootstrapForm: boolean;
  bootstrapLabelDraft: string;
  bootstrapTtlSecondsDraft: string;

  showCreateOAuthClientForm: boolean;
  oauthClientNameDraft: string;
  oauthClientIdDraft: string;
  oauthRedirectUrisDraft: string;
  oauthClientConfidentialDraft: boolean;
  oauthClientScopesDraft: string[];

  remoteDraftRevision: string | null;
  remoteDraftDirty: boolean;
  remoteEnabledDraft: boolean;
  remoteWebUiEnabledDraft: boolean;
  remoteAllowDcrDraft: boolean;
  remoteListenDraft: string;
  remotePublicUrlDraft: string;
  remoteTlsCertDraft: string;
  remoteTlsKeyDraft: string;
  remoteTrustedProxiesDraft: string;
}

export const remoteDraftStore = createStore<RemoteDraftState>({
  showCreatePatForm: false,
  patLabelDraft: "",
  patTtlDaysDraft: "90",
  patScopesDraft: ["armari:read", "armari:content"],
  patAllowlistDraft: "",

  deriveParentId: null,
  deriveLabelDraft: "",
  deriveTtlSecondsDraft: "3600",

  showBootstrapForm: false,
  bootstrapLabelDraft: "",
  bootstrapTtlSecondsDraft: "900",

  showCreateOAuthClientForm: false,
  oauthClientNameDraft: "",
  oauthClientIdDraft: "",
  oauthRedirectUrisDraft: "",
  oauthClientConfidentialDraft: false,
  oauthClientScopesDraft: ["armari:read", "armari:content"],

  remoteDraftRevision: null,
  remoteDraftDirty: false,
  remoteEnabledDraft: false,
  remoteWebUiEnabledDraft: false,
  remoteAllowDcrDraft: false,
  remoteListenDraft: "",
  remotePublicUrlDraft: "",
  remoteTlsCertDraft: "",
  remoteTlsKeyDraft: "",
  remoteTrustedProxiesDraft: "",
});
