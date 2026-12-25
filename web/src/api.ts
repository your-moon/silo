import { createEffect, createSignal, on, onCleanup } from "solid-js";
import { createStore, reconcile } from "solid-js/store";
import { due, EVERY, stream, type Topic, watches } from "./stream";

const news = stream(typeof EventSource === "undefined" ? undefined : () => new EventSource("/api/v1/ui/events"), () => document.hidden);
document.addEventListener("visibilitychange", news.sync);

const seen = new Map<string, unknown>(); // the last answer of every address, so going back shows it at once

/**
 * The live answer of an address: read again, while the page is visible, when the server says that one of the topics it
 * watches changed, and every 15 s when it cannot say so. New data is merged into the old, so only what changed is redrawn; scroll, focus and
 * open rows stay. On an error the last answer stays, with the error. An empty address asks nothing.
 */
export function live<T extends object>(url: () => string, key = "ID", watch: readonly Topic[] = watches(url())) {
  const [store, set] = createStore<{ v?: T }>({});
  const [error, setError] = createSignal("");
  const [busy, setBusy] = createSignal(true); // showing nothing yet, or the answer to another question
  const [stamp, setStamp] = createSignal(Date.now());
  let ctl: AbortController | undefined;
  let missed = false; // something changed while an answer was on its way

  async function load(u: string) {
    ctl?.abort();
    const mine = (ctl = new AbortController());
    missed = false;
    try {
      const r = await fetch(u, { signal: mine.signal });
      if (!r.ok) throw new Error(r.status === 404 ? "404" : `the server answered ${r.status}`);
      const v = (await r.json()) as T;
      if (mine.signal.aborted) return;
      if (seen.size > 40) seen.clear();
      seen.set(u, v);
      set("v", reconcile(structuredClone(v), { key }) as never);
      setStamp(Date.now());
      setError("");
      setBusy(false);
    } catch (e) {
      if (mine.signal.aborted) return;
      setError(e instanceof TypeError ? "the server cannot be reached" : (e as Error).message);
      setBusy(false);
    }
    ctl = undefined;
    if (missed) again();
  }

  createEffect(
    on(url, (u) => {
      if (!u) return;
      const old = seen.get(u) as T | undefined;
      if (old) set("v", reconcile(structuredClone(old), { key }) as never);
      setBusy(!old);
      void load(u);
    }),
  );
  const again = () => document.hidden || !url() || void load(url());
  // An answer on its way is waited for: starting over with every change would never finish one on a busy pool.
  const off = news.on(() => (ctl ? (missed = true) : again()), watch);
  const timer = setInterval(() => due(news.up(), !!error(), Date.now() - stamp()) && again(), EVERY);
  document.addEventListener("visibilitychange", again);
  onCleanup(() => {
    off();
    clearInterval(timer);
    document.removeEventListener("visibilitychange", again);
    ctl?.abort();
  });
  /** Seconds since the answer came, counting: what runs keeps running between two answers. */
  const since = () => Math.max(0, Math.floor((second() - stamp()) / 1000));
  return { get v() { return store.v; }, error, busy, since };
}

const [second, setSecond] = createSignal(Date.now());
setInterval(() => document.hidden || setSecond(Date.now()), 1000);
