import { html, nothing, type TemplateResult } from "lit-html";
import "./wizard.css";
import { ACTION_TABLE } from "../../../api/actions.gen";
import { appStore } from "../../../shell/app";
import { useMessages } from "../../../i18n/i18n";
import type { Messages } from "../../../locales";
import { button, handleSegmentedKeyDown, textInput, type SegmentedOption } from "../../../ui/controls";
import { icon, type IconName } from "../../../ui/icons";
import { formatShortcut, isImeComposing, parseAccelerator } from "../../../ui/keyboard";
import {
  WIZARD_MODES,
  WIZARD_STEPS,
  advanceWizard,
  chooseWizardMode,
  finishWizard,
  pickWizardLibraryDir,
  retreatWizard,
  setWizardLibraryDir,
  setWizardName,
  submitWizard,
  wizardCanGoBack,
  wizardCanSubmit,
  wizardStore,
  type WizardMode,
  type WizardState,
} from "../state/wizard";
import { isDesktopHost } from "../../../api/host";
import { focusPanelInitialTarget } from "../../../ui/overlay";

const MODE_ICONS: Record<WizardMode, IconName> = {
  offline: "lock",
  no_upstream: "shield",
  identifiers_only: "tag",
  identifiers_and_title: "file-text",
};

function modeTexts(mode: WizardMode, m: Messages): { title: string; desc: string } {
  switch (mode) {
    case "offline":
      return { title: m.outboundOffline(), desc: m.onboardingModeOfflineDesc() };
    case "no_upstream":
      return { title: m.outboundNoUpstream(), desc: m.settingsOutboundNoUpstreamDesc() };
    case "identifiers_only":
      return { title: m.outboundIdentifiers(), desc: m.onboardingModeIdentifierDesc() };
    case "identifiers_and_title":
      return { title: m.outboundIdentifiersAndTitle(), desc: m.onboardingModeBothDesc() };
  }
}

function shortcutText(actionId: string): string {
  const entry = ACTION_TABLE.find((a) => a.id === actionId);
  const platform = appStore.get().platform;
  const spec = entry?.defaultShortcut ? parseAccelerator(entry.defaultShortcut, platform) : null;
  return spec ? formatShortcut(spec, platform) : "";
}

function renderSteps(s: WizardState, m: Messages): TemplateResult {
  const current = WIZARD_STEPS.indexOf(s.step);
  return html`<ol class="wiz-steps" aria-label=${m.wizardStepOf(String(current + 1), String(WIZARD_STEPS.length))}>
    ${WIZARD_STEPS.map(
      (step, i) => html`<li
        class="wiz-dot ${i === current ? "is-current" : i < current ? "is-past" : ""}"
        aria-current=${i === current ? "step" : nothing}
        data-wizard-step=${step}
      ></li>`,
    )}
  </ol>`;
}

function renderNetworkStep(s: WizardState, m: Messages): TemplateResult {
  const options: Array<SegmentedOption<WizardMode>> = WIZARD_MODES.map((mode) => ({ value: mode }));
  return html`
    <h1 class="wiz-title" id="wiz-title">${m.onboardingTitle()}</h1>
    <p class="wiz-lede">${m.onboardingSubtitle()}</p>
    <div
      class="wiz-choices"
      role="radiogroup"
      aria-labelledby="wiz-title"
      @keydown=${(e: KeyboardEvent) => handleSegmentedKeyDown(e, options, s.mode, chooseWizardMode)}
    >
      ${WIZARD_MODES.map((mode) => {
        const active = mode === s.mode;
        const t = modeTexts(mode, m);
        return html`<button
          type="button"
          role="radio"
          class="wiz-choice ${active ? "is-active" : ""}"
          data-seg-value=${mode}
          aria-checked=${active ? "true" : "false"}
          tabindex=${active ? "0" : "-1"}
          @click=${() => chooseWizardMode(mode)}
        >
          <span class="wiz-choice-mark">${icon(MODE_ICONS[mode], 16, { active })}</span>
          <span class="wiz-choice-text">
            <span class="wiz-choice-title">${t.title}</span>
            <span class="wiz-choice-desc">${t.desc}</span>
          </span>
          <span class="wiz-choice-radio" aria-hidden="true">${active ? icon("check", 12) : nothing}</span>
        </button>`;
      })}
    </div>
    <p class="wiz-note">${m.onboardingNotice()} ${m.wizardPublishNote()}</p>
  `;
}

function renderLibraryStep(s: WizardState, m: Messages, onRefresh: () => void): TemplateResult {
  const nameValue = s.name ?? m.defaultLibraryName();
  return html`
    <h1 class="wiz-title" id="wiz-title">${m.wizardLibraryTitle()}</h1>
    <p class="wiz-lede">${m.wizardLibrarySubtitle()}</p>
    <div class="wiz-form">
      <label class="wiz-control">
        <span class="wiz-label">${m.wizardLibraryNameLabel()}</span>
        ${textInput({
          value: nameValue,
          ariaLabel: m.wizardLibraryNameLabel(),
          dialogFocus: true,
          disabled: s.submitting,
          onInput: (v) => {
            setWizardName(v);
            onRefresh();
          },
        })}
      </label>
      <div class="wiz-control">
        <label class="wiz-label" for="wiz-dir">${m.wizardLibraryDirLabel()}</label>
        <div class="wiz-dir">
          <input
            id="wiz-dir"
            class="ui-input ui-control-md wiz-dir-input"
            type="text"
            spellcheck="false"
            .value=${s.libraryDir}
            title=${s.libraryDir}
            ?disabled=${s.submitting}
            @input=${(e: InputEvent) => {
              setWizardLibraryDir((e.target as HTMLInputElement).value);
              onRefresh();
            }}
          />
          ${isDesktopHost()
            ? button({
                label: m.wizardBrowseBtn(),
                variant: "secondary",
                iconName: "folder",
                disabled: s.submitting,
                onClick: () => void pickWizardLibraryDir(m.wizardPickFolderTitle()),
              })
            : nothing}
        </div>
        <span class="wiz-hint">${m.wizardLibraryDirHint()}</span>
        ${s.cloudSynced
          ? html`<div class="wiz-callout" role="note">
              <span class="wiz-callout-mark" aria-hidden="true">${icon("cloud", 16)}</span>
              <span>${m.wizardCloudSyncWarning()}</span>
            </div>`
          : nothing}
        ${s.dataDir ? html`<span class="wiz-hint">${m.wizardDataDirNote(s.dataDir)}</span>` : nothing}
      </div>
    </div>
  `;
}

function renderDoneStep(m: Messages): TemplateResult {
  const importKey = shortcutText("file.import.files");
  const quickKey = shortcutText("cite.quickPaste");
  return html`
    <div class="wiz-done-mark" aria-hidden="true">${icon("check", 20)}</div>
    <h1 class="wiz-title" id="wiz-title">${m.wizardDoneTitle()}</h1>
    <p class="wiz-lede">${m.wizardDoneSubtitle()}</p>
    <ul class="wiz-tips">
      <li class="wiz-tip">
        <span class="wiz-tip-mark">${icon("upload", 16)}</span>
        <span>${m.wizardTipImport(importKey)}</span>
      </li>
      <li class="wiz-tip">
        <span class="wiz-tip-mark">${icon("quote", 16)}</span>
        <span>${m.wizardTipQuickPaste(quickKey)}</span>
      </li>
    </ul>
  `;
}

/** Runs the page's primary action; shared by the button and the Enter key. */
function primaryAction(s: WizardState, m: Messages): void {
  if (s.step === "network") advanceWizard();
  else if (s.step === "library") void submitWizard(m.wizardCreateFailed());
  else void finishWizard();
}

let focusedStep: string | null = null;

/**
 * Moves keyboard focus into the wizard when it appears, on every page change (including the done page
 * after submit) and whenever a disabled button dropped it, so Enter works at once and screen readers
 * announce the new page. Call after each render.
 */
export function syncWizardFocus(root: ParentNode, active: Element | null = document.activeElement): void {
  const panel = root.querySelector<HTMLElement>(".wiz-panel");
  if (!panel) {
    focusedStep = null;
    return;
  }
  const step = panel.dataset.wizardCurrent ?? "";
  const lost = !active || !panel.contains(active);
  if (step !== focusedStep || lost) {
    focusedStep = step;
    focusPanelInitialTarget(panel);
  }
}

function onKeyDown(e: KeyboardEvent, m: Messages): void {
  // Escape steps back (never closes the wizard: the app has no library behind it yet).
  if (e.key === "Escape" && !isImeComposing(e)) {
    const cur = wizardStore.get();
    if (wizardCanGoBack(cur)) {
      e.preventDefault();
      retreatWizard();
    }
    return;
  }
  if (e.key !== "Enter" || isImeComposing(e)) return;
  const target = e.target as HTMLElement | null;
  // A focused push button keeps its own Enter; the radio cards and text inputs mean "continue".
  if (target?.tagName === "BUTTON" && target.getAttribute("role") !== "radio") return;
  const s = wizardStore.get();
  if (s.step === "library" && !wizardCanSubmit(s)) return;
  e.preventDefault();
  primaryAction(s, m);
}

/**
 * The first-run wizard: replaces the whole app until the host has created the first library, so
 * nothing library-scoped is rendered or requested before then (spec §13.3, M-H-05).
 */
export function renderWizard(onRefresh: () => void): TemplateResult {
  const s = wizardStore.get();
  const { m } = useMessages();
  const primaryLabel =
    s.step === "network"
      ? m.wizardNextBtn()
      : s.step === "library"
        ? s.submitting
          ? m.wizardCreating()
          : m.wizardCreateBtn()
        : m.wizardStartBtn();
  const primaryDisabled = s.step === "library" && !wizardCanSubmit(s) && !s.submitting;

  return html`<div class="wiz" data-testid="first-run-wizard" @keydown=${(e: KeyboardEvent) => onKeyDown(e, m)}>
    <div class="wiz-drag"></div>
    <main class="wiz-panel" aria-labelledby="wiz-title" data-wizard-current=${s.step}>
      <header class="wiz-head">
        <span class="wiz-mark" aria-hidden="true">${icon("library", 20, { active: true })}</span>
        <span class="wiz-eyebrow">${m.wizardWelcome()}</span>
      </header>
      <section class="wiz-body">
        ${s.step === "network"
          ? renderNetworkStep(s, m)
          : s.step === "library"
            ? renderLibraryStep(s, m, onRefresh)
            : renderDoneStep(m)}
      </section>
      ${s.error ? html`<p class="wiz-error" role="alert">${icon("circle-alert", 14)}<span>${s.error}</span></p>` : nothing}
      <footer class="wiz-foot">
        ${renderSteps(s, m)}
        <div class="wiz-actions">
          ${wizardCanGoBack(s)
            ? button({ label: m.wizardBackBtn(), variant: "ghost", iconName: "chevron-left", onClick: retreatWizard })
            : nothing}
          ${button({
            label: primaryLabel,
            variant: "primary",
            loading: s.submitting,
            disabled: primaryDisabled,
            dialogFocus: s.step !== "library",
            onClick: () => primaryAction(s, m),
          })}
        </div>
      </footer>
    </main>
  </div>`;
}
