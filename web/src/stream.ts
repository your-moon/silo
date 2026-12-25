/** The part of an EventSource this needs. */
export type Source = Pick<EventSource, "readyState" | "addEventListener" | "close">;

/**
 * What the server counts apart: "gen" moves with every snapshot and pulse of a host, "waiting" with every round of
 * questions to GitLab about waiting jobs (each 25 s), "gitlab" when it told something new about a pipeline.
 */
export type Topic = "gen" | "waiting" | "gitlab";

/** What an address depends on unless its page says otherwise. The navigation names hosts only. */
export const watches = (url: string): readonly Topic[] => (url === "/api/v1/ui/nav" ? ["gen"] : ["gen", "gitlab"]);

type Stamp = Partial<Record<Topic, number>>;
const read = (data: string): Stamp | undefined => {
  try {
    const v: unknown = JSON.parse(data);
    return v && typeof v === "object" ? v : undefined;
  } catch {
    return undefined; // the timer asks instead
  }
};

const CLOSED = 2;
export const BURST = 500; // ms: what changes within it is one refresh
const RETRY = 30_000; // after the server refused; a lost connection the browser opens again by itself

/**
 * One line to the server for the whole page, which says which counts moved and not what is new. It is open while the page
 * is visible and something listens: over plain HTTP a browser gives a site six connections, and hidden tabs would hold
 * them all.
 */
export function stream(open: (() => Source) | undefined, hidden: () => boolean) {
  const subs = new Set<{ f: () => void; topics: readonly Topic[] }>();
  let src: Source | undefined;
  let up = false;
  let last: Stamp | undefined;
  const news = new Set<Topic>(); // what changed in this burst
  let burst: ReturnType<typeof setTimeout> | undefined;
  let retry: ReturnType<typeof setTimeout> | undefined;

  const changed = () => {
    burst ??= setTimeout(() => {
      burst = undefined;
      const hear = [...subs].filter((s) => s.topics.some((t) => news.has(t)));
      news.clear();
      for (const s of hear) s.f();
    }, BURST);
  };
  const said = (e: Event) => {
    const now = read((e as MessageEvent<string>).data);
    if (!now) return;
    if (last) for (const t of ["gen", "waiting", "gitlab"] as const) if (now[t] !== last[t]) news.add(t);
    last = now;
    if (news.size) changed();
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
      news.clear();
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
    /** Calls f when one of the topics changed, until the returned function is called. */
    on(f: () => void, topics: readonly Topic[] = watches("")) {
      const sub = { f, topics };
      subs.add(sub);
      sync();
      return () => {
        subs.delete(sub);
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
