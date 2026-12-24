import { createEffect, createSignal, on, onCleanup } from "solid-js";
import { createStore, reconcile } from "solid-js/store";

const EVERY = 15_000;
const seen = new Map<string, unknown>(); // the last answer of every address, so going back shows it at once

/**
 * The live answer of an address: read again every 15 s while the page is visible. New data is merged into the old, so
 * only what changed is redrawn; scroll, focus and open rows stay. On an error the last answer stays, with the error.
 */
export function live<T extends object>(url: () => string, key = "ID") {
  const [store, set] = createStore<{ v?: T }>({});
  const [error, setError] = createSignal("");
  const [busy, setBusy] = createSignal(true); // showing nothing yet, or the answer to another question
  let ctl: AbortController | undefined;

  async function load(u: string) {
    ctl?.abort();
    const mine = (ctl = new AbortController());
    try {
      const r = await fetch(u, { signal: mine.signal });
      if (!r.ok) throw new Error(r.status === 404 ? "404" : `the server answered ${r.status}`);
      const v = (await r.json()) as T;
      if (mine.signal.aborted) return;
      if (seen.size > 40) seen.clear();
      seen.set(u, v);
      set("v", reconcile(structuredClone(v), { key }) as never);
      setError("");
      setBusy(false);
    } catch (e) {
      if (mine.signal.aborted) return;
      setError(e instanceof TypeError ? "the server cannot be reached" : (e as Error).message);
      setBusy(false);
    }
  }

  createEffect(
    on(url, (u) => {
      const old = seen.get(u) as T | undefined;
      if (old) set("v", reconcile(structuredClone(old), { key }) as never);
      setBusy(!old);
      void load(u);
    }),
  );
  const again = () => document.hidden || void load(url());
  const timer = setInterval(again, EVERY);
  document.addEventListener("visibilitychange", again);
  onCleanup(() => {
    clearInterval(timer);
    document.removeEventListener("visibilitychange", again);
    ctl?.abort();
  });
  return { get v() { return store.v; }, error, busy };
}
