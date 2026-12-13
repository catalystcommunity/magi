// The notices of the personas in the shell: a page in a banner above the
// views, the other urgencies in the tray. Both show the open notices of
// attention.ts, so an acknowledgement on another device closes them here.
import { createSignal, onCleanup } from "solid-js";
import { For, Show } from "./flow.ts";
import { personaName } from "./api.ts";
import { tray, dismiss, askForNotifications } from "./attention.ts";
import type { Notice } from "../../../clients/typescript/magi/types.gen.ts";

// A page stays until the person acknowledges it (record 0017). The banner
// has no other way to close it: no "Dismiss", no close on a click outside.
export function PageBanner() {
  const pages = () => tray().filter((n) => n.urgency === "page");
  // The banner is in the flow, the tray is fixed. The tray keeps out of the
  // height of the banner (style.css), so it never covers an Acknowledge
  // button. A removed banner has the height 0.
  const keepTrayOut = (el: HTMLElement) => {
    const root = document.documentElement.style;
    const ro = new ResizeObserver(() => root.setProperty("--pages-height", el.offsetHeight + "px"));
    ro.observe(el);
    onCleanup(() => { ro.disconnect(); root.removeProperty("--pages-height"); });
  };
  return <Show when={() => pages().length > 0}>
    <div class="pages" ref={keepTrayOut}>
      <For each={pages}>{(n: Notice) =>
        <section class="page-banner" role="alert">
          <div class="page-banner-body">
            <span class="page-banner-from">{personaName(n.persona)}</span>
            <h2 class="page-banner-title">{n.title}</h2>
            <p class="page-banner-text">{n.text}</p>
          </div>
          <button class="page-banner-ack" onClick={() => dismiss(n.id)}>Acknowledge</button>
        </section>}
      </For>
    </div>
  </Show>;
}

// The notices of the personas: the newest at the bottom, until the person
// dismisses them here or on another device.
export function NoticeTray() {
  const [open, setOpen] = createSignal<string | null>(null);
  const canAsk = () => "Notification" in window && Notification.permission === "default";
  const notices = () => tray().filter((n) => n.urgency !== "page");
  return <Show when={() => notices().length > 0}>
    <aside class="tray" aria-label="Notices" aria-live="polite">
      <For each={notices}>{(n: Notice) =>
        <article class={"tray-item " + n.urgency}>
          <header>
            <span class="tray-from">{personaName(n.persona)}</span>
            <h2 class="tray-title">{n.title}</h2>
          </header>
          <p class={() => "tray-text" + (open() === n.id ? " open" : "")} onClick={() => setOpen(open() === n.id ? null : n.id)}>{n.text}</p>
          <div class="tray-actions">
            <button class="text-button" onClick={() => setOpen(open() === n.id ? null : n.id)}>{() => (open() === n.id ? "Less" : "Read")}</button>
            <button class="text-button" onClick={() => dismiss(n.id)}>Dismiss</button>
          </div>
        </article>}
      </For>
      <Show when={canAsk}>
        <button class="text-button tray-ask" onClick={askForNotifications}>Show notices when this tab is hidden</button>
      </Show>
    </aside>
  </Show>;
}
