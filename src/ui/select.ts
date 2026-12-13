import { html, nothing, type TemplateResult } from "lit-html";
import { Directive, directive, type ChildPart, type PartInfo } from "lit-html/directive.js";
import { icon } from "./icons";

export type ControlSize = "xs" | "sm" | "md" | "lg";

export interface SelectOption<T extends string = string> {
  value: T;
  label: string;
  disabled?: boolean;
}

export interface SelectOptionGroup<T extends string = string> {
  label: string;
  options: Array<SelectOption<T>>;
}

export interface SelectProps<T extends string = string> {
  value: T;
  options: Array<SelectOption<T> | SelectOptionGroup<T>>;
  ariaLabel: string;
  size?: ControlSize;
  placeholder?: string;
  disabled?: boolean;
  error?: string;
  id?: string;
  dialogFocus?: boolean;
  className?: string;
  onChange?: (next: T, e: Event) => void;
}

function isOptionGroup<T extends string>(
  entry: SelectOption<T> | SelectOptionGroup<T>,
): entry is SelectOptionGroup<T> {
  return "options" in entry;
}

/**
 * Synchronizes `<select>.value` strictly AFTER child `<option>` parts have
 * committed in `lit-html` tree order, avoiding premature `.value` writes while
 * `<select>.options` still holds the previous render's option list.
 */
class SyncSelectValueDirective extends Directive {
  constructor(partInfo: PartInfo) {
    super(partInfo);
  }

  render(_value: string): typeof nothing {
    return nothing;
  }

  override update(part: ChildPart, [value]: [string]): typeof nothing {
    const el = (part as Partial<ChildPart>).parentNode;
    if (el instanceof HTMLSelectElement && el.value !== value) {
      el.value = value;
    }
    return nothing;
  }
}

const syncSelectValue = directive(SyncSelectValueDirective);

/**
 * Tokenized native `<select>` wrapper with consistent sm/md/lg control height,
 * RTL-safe chevron positioning, `:focus-visible` ring, and error/disabled states.
 */
export function select<T extends string = string>(props: SelectProps<T>): TemplateResult {
  const size = props.size ?? "md";
  const errClass = props.error ? "is-error" : "";
  const disClass = props.disabled ? "is-disabled" : "";

  return html`<div class="ui-select-wrap ui-control-${size} ${errClass} ${disClass} ${props.className ?? ""}">
    <select
      id=${props.id ?? nothing}
      class="ui-select"
      aria-label=${props.ariaLabel}
      aria-invalid=${props.error ? "true" : "false"}
      ?disabled=${Boolean(props.disabled)}
      ?data-dialog-focus=${Boolean(props.dialogFocus)}
      @change=${(e: Event) => {
        const el = e.target as HTMLSelectElement;
        props.onChange?.(el.value as T, e);
      }}
    >
      ${props.placeholder !== undefined
        ? html`<option
            value=""
            ?selected=${props.value === ""}
            .selected=${props.value === ""}
            disabled
          >${props.placeholder}</option>`
        : nothing}
      ${props.options.map((entry) =>
        isOptionGroup(entry)
          ? html`<optgroup label=${entry.label}>
              ${entry.options.map(
                (opt) => html`<option
                  value=${opt.value}
                  ?selected=${opt.value === props.value}
                  .selected=${opt.value === props.value}
                  ?disabled=${Boolean(opt.disabled)}
                >${opt.label}</option>`,
              )}
            </optgroup>`
          : html`<option
              value=${entry.value}
              ?selected=${entry.value === props.value}
              .selected=${entry.value === props.value}
              ?disabled=${Boolean(entry.disabled)}
            >${entry.label}</option>`,
      )}
      ${syncSelectValue(props.value)}
    </select>
    <span class="ui-select-chevron" aria-hidden="true">${icon("chevron-down", 12)}</span>
  </div>`;
}
