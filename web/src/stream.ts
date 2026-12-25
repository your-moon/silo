/** The part of an EventSource this needs. */
export type Source = Pick<EventSource, "readyState" | "addEventListener" | "close">;

const CLOSED = 2;
export const BURST = 500; // ms: what changes within it is one refresh
const RETRY = 30_000; // after the server refused; a lost connection the browser opens again by itself

/**
 * One line to the server for the whole page, which says that something changed and not what. It is open while the page
 * is visible and something listens: over plain HTTP a browser gives a site six connections, and hidden tabs would hold
 * them all.
 */
export function stream(open: (() => Source) | undefined, hidden: () => boolean) {
  const subs = new Set<() => void>();
  let src: Source | undefined;
  let up = false;
  let last: string | undefined;
  let burst: ReturnType<typeof setTimeout> | undefined;
  let retry: ReturnType<typeof setTimeout> | undefined;

  const changed = () => {
    burst ??= setTimeout(() => {
      burst = undefined;
      for (const f of [...subs]) f();
    }, BURST);
  };
  const said = (e: Event) => {
    const data = (e as MessageEvent<string>).data;
    const news = last !== undefined && data !== last;
    last = data;
    if (news) changed();
  };
  const shut = () => {
    src?.close();
    src = undefined;
    up = false;
  };
  /** Opens or closes the line as the page now needs it. */
  function sync() {
    if (hidden() || !subs.size) {
      clearTimeout(retry);
      clearTimeout(burst);
      retry = burst = undefined;
      return shut();
    }
    if (!open || src || retry) return;
    let mine: Source;
    try {
      mine = src = open();
    } catch {
      return; // the timer asks instead
    }
    mine.addEventListener("open", () => mine === src && (up = true));
    // "tick" is where things stand when the line opens: news only if it was open before and missed something.
    for (const name of ["tick", "update"]) mine.addEventListener(name, (e) => mine === src && said(e));
    mine.addEventListener("error", () => {
      if (mine !== src) return;
      up = false;
      if (mine.readyState !== CLOSED) return;
      shut();
      retry = setTimeout(() => ((retry = undefined), sync()), RETRY);
    });
  }
  return {
    sync,
    up: () => up,
    /** Calls f when something changed, until the returned function is called. */
    on(f: () => void) {
      subs.add(f);
      sync();
      return () => {
        subs.delete(f);
        // Going to another page takes the last listener away and brings the next: that is no reason to hang up.
        queueMicrotask(sync);
      };
    },
  };
}

export const EVERY = 15_000;
const RELAXED = 52_500; // the fourth tick of the timer, whatever a slow answer took of the first

/** Whether the timer has to ask. With the line open only ages and running times move unsaid, so once a minute will do. */
export const due = (up: boolean, failed: boolean, age: number) => !up || failed || age >= RELAXED;
