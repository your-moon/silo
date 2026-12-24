import { batch, createSignal } from "solid-js";

// Six addresses need no router library: the path and the query are two signals.
const [path, setPath] = createSignal(location.pathname);
const [search, setSearch] = createSignal(location.search);
export { path };
export const param = (name: string) => new URLSearchParams(search()).get(name) ?? "";

const read = () => batch(() => (setPath(location.pathname), setSearch(location.search)));
addEventListener("popstate", read);

export function go(href: string) {
  history.pushState(null, "", href);
  read();
  document.querySelector("main")?.scrollTo(0, 0);
}

/** Changes the query of this page. Typing in a filter replaces the entry; opening something adds one, so Back closes it. */
export function setParams(values: Record<string, string>, mode: "push" | "replace" = "replace") {
  const q = new URLSearchParams(location.search);
  for (const [k, v] of Object.entries(values)) v ? q.set(k, v) : q.delete(k);
  const s = q.toString();
  history[mode === "push" ? "pushState" : "replaceState"](null, "", location.pathname + (s ? `?${s}` : ""));
  read();
}

/** Plain links work as links; a plain click on one of ours skips the page load. */
addEventListener("click", (e: MouseEvent) => {
  if (e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const a = (e.target as Element).closest?.("a");
  if (!a || a.target || a.origin !== location.origin || a.hasAttribute("download") || (a.pathname === location.pathname && a.hash)) return;
  if (/^\/(api|assets|metrics|healthz|download|deploy|install)/.test(a.pathname)) return;
  e.preventDefault();
  go(a.pathname + a.search);
});
