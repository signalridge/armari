/** Public surface of the onboarding feature (first-run wizard). The entry point imports only from here. */
export { renderWizard, syncWizardFocus } from "./view/WizardView";
export {
  WIZARD_MODES,
  WIZARD_STEPS,
  loadWizardSetup,
  registerWizardCompletion,
  wizardStore,
  type WizardMode,
  type WizardState,
  type WizardStep,
} from "./state";
