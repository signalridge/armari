/** State surface of the onboarding feature (first-run wizard). Cycle-safe: never loads views. */
export {
  WIZARD_MODES,
  WIZARD_STEPS,
  advanceWizard,
  finishWizard,
  loadWizardSetup,
  registerWizardCompletion,
  retreatWizard,
  wizardStore,
  type WizardMode,
  type WizardState,
  type WizardStep,
} from "./wizard";
