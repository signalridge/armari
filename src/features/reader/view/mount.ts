import { html, nothing, render, type TemplateResult } from "lit-html";
import { ref } from "lit-html/directives/ref.js";
import { annotationsStore, flushAllPendingNoteSaves } from "./annotationsState";
import { disposeReaderShortcuts, renderReaderViewShell } from "./ReaderView";
import {
  closeActiveViewer,
  openReaderTarget,
  readerStore,
} from "./readerState";
import { createRenderScheduler } from "../../../ui/store";
import type { Locator } from "../../../api/locator";

/** Props passed by `ReaderMountView` to the reader mount entry. */
export interface ReaderMountProps {
  paperId: string;
  attachmentId?: string;
  page?: number;
  locator?: Locator;
  noAttachmentMessage?: string;
  onClose: () => void;
}

interface MountHostState {
  hostEl: HTMLElement;
  targetKey: string;
  onClose: () => void;
  unsubReader: () => void;
  unsubAnn: () => void;
  disposeScheduler: () => void;
  scheduleRender: () => void;
}

const hosts = new WeakMap<HTMLElement, MountHostState>();
let activeHost: HTMLElement | null = null;
let latestProps: ReaderMountProps | null = null;
let targetSyncQueued = false;
type MountRenderFn = (tpl: TemplateResult | typeof nothing, container: HTMLElement) => void;
let renderImpl: MountRenderFn = (tpl, container) => render(tpl, container);

export function setMountRenderForTests(fn: MountRenderFn | null): void {
  renderImpl = fn ?? ((tpl, container) => render(tpl, container));
}

function computeTargetKey(props: ReaderMountProps): string {
  const locKey = props.locator
    ? `${props.locator.attachment_id ?? ""}:${props.locator.sha256 ?? ""}:${props.locator.page_index}:${props.locator.page_label ?? ""}:${JSON.stringify(props.locator.rects ?? [])}:${props.locator.quote ?? ""}`
    : "";
  return `${props.paperId}:${props.attachmentId ?? ""}:${props.page ?? ""}:${locKey}`;
}

function syncMountedTarget(el: HTMLElement, props: ReaderMountProps): void {
  const state = hosts.get(el);
  if (!state) return;
  state.onClose = props.onClose;
  const targetKey = computeTargetKey(props);
  if (state.targetKey !== targetKey) {
    state.targetKey = targetKey;
    void openReaderTarget({
      paperId: props.paperId,
      attachmentId: props.attachmentId,
      page: props.page,
      locator: props.locator,
      noAttachmentMessage: props.noAttachmentMessage,
    });
  }
}

function scheduleTargetSync(el: HTMLElement): void {
  if (targetSyncQueued) return;
  targetSyncQueued = true;
  queueMicrotask(() => {
    targetSyncQueued = false;
    if (activeHost !== el || el.isConnected === false || !latestProps) return;
    syncMountedTarget(el, latestProps);
  });
}

function teardownHost(el: HTMLElement): void {
  const state = hosts.get(el);
  if (!state) return;
  targetSyncQueued = false;
  state.unsubReader();
  state.unsubAnn();
  state.disposeScheduler();
  disposeReaderShortcuts();
  void flushAllPendingNoteSaves();
  renderImpl(nothing, el);
  hosts.delete(el);
  void closeActiveViewer();
}

function bindHost(el?: Element): void {
  if (!(el instanceof HTMLElement)) {
    if (activeHost) {
      teardownHost(activeHost);
      activeHost = null;
    }
    return;
  }

  const props = latestProps;
  if (!props) return;
  if (activeHost && activeHost !== el) {
    teardownHost(activeHost);
  }
  activeHost = el;

  let state = hosts.get(el);
  if (!state) {
    const paint = () => {
      if (!state) return;
      renderImpl(
        renderReaderViewShell({
          onClose: () => state!.onClose(),
          onChanged: state.scheduleRender,
        }),
        el,
      );
    };
    const scheduler = createRenderScheduler(paint);
    const trigger = () => scheduler.schedule();
    const unsubReader = readerStore.subscribe(trigger);
    const unsubAnn = annotationsStore.subscribe(trigger);

    state = {
      hostEl: el,
      targetKey: "",
      onClose: props.onClose,
      unsubReader,
      unsubAnn,
      disposeScheduler: () => scheduler.dispose(),
      scheduleRender: trigger,
    };
    hosts.set(el, state);
    paint();
  }

  syncMountedTarget(el, props);
}

/**
 * Renders the full armari PDF reader into the host container provided by `ReaderMountView`.
 */
export function renderReaderView(props: ReaderMountProps): TemplateResult {
  latestProps = props;
  if (activeHost && activeHost.isConnected !== false) {
    scheduleTargetSync(activeHost);
  }
  return html`<div class="armari-reader-mount" ${ref(bindHost)}></div>`;
}
