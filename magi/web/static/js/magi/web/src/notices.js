import { jsx as _jsx, jsxs as _jsxs } from "solid-js/h/jsx-runtime";
// The notices of the personas in the shell: a page in a banner above the
// views, the other urgencies in the tray. Both show the open notices of
// attention.ts, so an acknowledgement on another device closes them here.
import { createSignal, onCleanup } from "solid-js";
import { For, Show } from "./flow.js";
import { personaName } from "./api.js";
import { tray, dismiss, askForNotifications } from "./attention.js";
// A page stays until the person acknowledges it (record 0017). The banner
// has no other way to close it: no "Dismiss", no close on a click outside.
export function PageBanner() {
    const pages = () => tray().filter((n) => n.urgency === "page");
    // The banner is in the flow, the tray is fixed. The tray keeps out of the
    // height of the banner (style.css), so it never covers an Acknowledge
    // button. A removed banner has the height 0.
    const keepTrayOut = (el) => {
        const root = document.documentElement.style;
        const ro = new ResizeObserver(() => root.setProperty("--pages-height", el.offsetHeight + "px"));
        ro.observe(el);
        onCleanup(() => { ro.disconnect(); root.removeProperty("--pages-height"); });
    };
    return _jsx(Show, { when: () => pages().length > 0, children: _jsx("div", { class: "pages", ref: keepTrayOut, children: _jsx(For, { each: pages, children: (n) => _jsxs("section", { class: "page-banner", role: "alert", children: [_jsxs("div", { class: "page-banner-body", children: [_jsx("span", { class: "page-banner-from", children: personaName(n.persona) }), _jsx("h2", { class: "page-banner-title", children: n.title }), _jsx("p", { class: "page-banner-text", children: n.text })] }), _jsx("button", { class: "page-banner-ack", onClick: () => dismiss(n.id), children: "Acknowledge" })] }) }) }) });
}
// The notices of the personas: the newest at the bottom, until the person
// dismisses them here or on another device.
export function NoticeTray() {
    const [open, setOpen] = createSignal(null);
    const canAsk = () => "Notification" in window && Notification.permission === "default";
    const notices = () => tray().filter((n) => n.urgency !== "page");
    return _jsx(Show, { when: () => notices().length > 0, children: _jsxs("aside", { class: "tray", "aria-label": "Notices", "aria-live": "polite", children: [_jsx(For, { each: notices, children: (n) => _jsxs("article", { class: "tray-item " + n.urgency, children: [_jsxs("header", { children: [_jsx("span", { class: "tray-from", children: personaName(n.persona) }), _jsx("h2", { class: "tray-title", children: n.title })] }), _jsx("p", { class: () => "tray-text" + (open() === n.id ? " open" : ""), onClick: () => setOpen(open() === n.id ? null : n.id), children: n.text }), _jsxs("div", { class: "tray-actions", children: [_jsx("button", { class: "text-button", onClick: () => setOpen(open() === n.id ? null : n.id), children: () => (open() === n.id ? "Less" : "Read") }), _jsx("button", { class: "text-button", onClick: () => dismiss(n.id), children: "Dismiss" })] })] }) }), _jsx(Show, { when: canAsk, children: _jsx("button", { class: "text-button tray-ask", onClick: askForNotifications, children: "Show notices when this tab is hidden" }) })] }) });
}
