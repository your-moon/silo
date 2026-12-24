import { createEffect, For, type JSX, type ParentProps, Show } from "solid-js";
import { ago, dayParts } from "./format";
import type { Alert, Chart, Fresh, Meter, Status, Tone } from "./types";

type Live = { v?: object; error: () => string; busy: () => boolean };

/** The frame of a page: its title and controls, then the content once there is some. */
export function Page(props: ParentProps<{ title: string; sub?: JSX.Element; controls?: JSX.Element; wide?: boolean; plain?: boolean; data: Live; missing?: string }>) {
  createEffect(() => (document.title = `${props.title} · Silo`));
  return (
    <>
      <header class="page-top" data-plain={props.plain || undefined}>
        <h1 classList={{ vh: props.plain }}>{props.title}</h1>
        <div class="page-end">{props.controls}</div>
        <Show when={props.sub}><p>{props.sub}</p></Show>
      </header>
      <div class={props.wide ? "wide" : "inner"} aria-busy={props.data.busy()}>
        <Show when={props.data.error()}>
          {(e) => (
            <p class="note" data-tone="danger" role="alert">
              {e() === "404" ? (props.missing ?? "Not found.") : `${props.data.v ? "This is the last answer" : "Nothing to show yet"}: ${e()}. Trying again every 15 s.`}
            </p>
          )}
        </Show>
        <Show when={props.data.v} fallback={<Show when={!props.data.error()}><Skeleton /></Show>}>
          {props.children}
        </Show>
      </div>
    </>
  );
}

const Skeleton = () => (
  <div class="skeleton" aria-label="Loading"><For each={[72, 94, 86, 90, 64]}>{(w) => <i style={{ width: `${w}%` }} />}</For></div>
);

export const Section = (props: ParentProps<{ id: string; title: string; lede?: JSX.Element }>) => (
  <section aria-labelledby={props.id}>
    <h2 id={props.id}>{props.title}</h2>
    <Show when={props.lede}><p>{props.lede}</p></Show>
    {props.children}
  </section>
);

/** A table; heads ending in ">" hold numbers and align right. drop names the columns (from 1) a phone has no room for. */
export const Table = (props: ParentProps<{ heads: string[]; label?: string; drop?: string }>) => (
  <div class="table">
    <table aria-label={props.label} data-drop={props.drop}>
      <thead><tr><For each={props.heads}>{(h) => <th class={h.endsWith(">") ? "n" : undefined}>{h.replace(">", "")}</th>}</For></tr></thead>
      {props.children}
    </table>
  </div>
);

export const Badge = (props: ParentProps<{ tone?: Tone }>) => <span class="badge" data-tone={props.tone}>{props.children}</span>;

/** A link when there is an address to link to, else the text. */
export const Name = (props: ParentProps<{ href?: string }>) => (
  <Show when={props.href} fallback={props.children}><a href={props.href}>{props.children}</a></Show>
);

export const Alerts = (props: { of: Alert[] }) => (
  <ul class="list">
    <For each={props.of}>
      {(a) => (
        <li>
          <Badge tone={a.Tone}>{a.Level}</Badge>
          <span><Show when={a.Host}><a href={`/hosts/${encodeURIComponent(a.Host)}`}>{a.Host}</a> </Show>{a.Message}</span>
        </li>
      )}
    </For>
  </ul>
);

export const MeterBar = (props: { of: Meter }) => (
  <span class="meter" role="img" aria-label={props.of.Label} data-below={props.of.Below || undefined}>
    <i style={{ width: `${props.of.Used}%` }} />
    <Show when={props.of.Keep}><b style={{ width: `${props.of.Keep}%` }} /></Show>
  </span>
);

const Now = (props: { of: Chart }) => <i class="now" style={{ top: `${props.of.EndPct}%` }} data-below={props.of.Below || undefined} />;

export const Spark = (props: { of: Chart }) => (
  <span class="spark">
    <svg viewBox="0 0 600 120" preserveAspectRatio="none" role="img" aria-label={props.of.Label}>
      <Show when={props.of.HasLimit}><line x1="0" x2="600" y1={props.of.LimitY} y2={props.of.LimitY} /></Show>
      <path d={props.of.Line} />
    </svg>
    <Now of={props.of} />
  </span>
);

export const DiskChart = (props: { of: Chart }) => (
  <div class="chart">
    <div class="y"><span>{props.of.Top}</span><span>used space</span></div>
    <div class="plot">
      <svg viewBox="0 0 600 120" preserveAspectRatio="none" role="img" aria-label={props.of.Label}>
        <Show when={props.of.HasLimit}>
          <rect class="zone" x="0" y="0" width="600" height={props.of.LimitY} />
          <line class="limit" x1="0" x2="600" y1={props.of.LimitY} y2={props.of.LimitY} />
        </Show>
        <path class="area" d={props.of.Area} />
        <path class="line" d={props.of.Line} />
      </svg>
      <Now of={props.of} />
    </div>
    <div class="y"><span>{props.of.Base}</span><Show when={props.of.HasLimit}><span>dashed: the reserve starts</span></Show></div>
    <div class="x"><span>{props.of.From}</span><span>{props.of.Mid}</span><span>now</span></div>
  </div>
);

/** One choice of a few. */
export const Choice = <T extends string>(props: { label: string; value: T; of: readonly (readonly [T, string])[]; set: (v: T) => void }) => (
  <div class="choice" role="group" aria-label={props.label}>
    <For each={props.of}>{([v, text]) => <button type="button" aria-pressed={props.value === v} onClick={() => props.set(v)}>{text}</button>}</For>
  </div>
);

/** How far behind the runners the page is: a minute with the pulse, up to 15 on a host that only scans. */
export const Lag = (props: { of: Fresh }) => (
  <span class="lag" data-late={props.of.Late?.length ? "" : undefined} title="How long ago the newest runner host was heard">
    Updated {ago(props.of.ReadS)} ago<For each={props.of.Late}>{(l) => <>, <span class="warn">{l.Host} {ago(l.S)} ago</span></>}</For>
  </span>
);

const ICONS = {
  search: "M7 2.750a4.250 4.250 0 100 8.500 4.250 4.250 0 000-8.500M10.250 10.250l3.250 3.250",
  up: "M4 10l4-4 4 4",
  down: "M4 6l4 4 4-4",
  close: "M4 4l8 8M12 4l-8 8",
  out: "M6 3.500H3.500v9h9V10M9 3h4v4M13 3L7.500 8.500",
};
export const Icon = (props: { name?: keyof typeof ICONS; children?: JSX.Element }) => (
  <svg class="ic" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
    {props.name ? <path d={ICONS[props.name]} /> : props.children}
  </svg>
);

export const Day = (props: { name: string }) => <>{dayParts(props.name)[0]}<small>{dayParts(props.name)[1]}</small></>;

const MARKS = {
  passed: "M7 12.500l3.500 3.500 7-8",
  warned: "M7 12.500l3.500 3.500 7-8",
  failed: "M7.500 7.500l9 9M16.500 7.500l-9 9",
  canceled: "M7 12h10",
  manual: "M9.500 7.500v9M14.500 7.500v9",
  queued: "M12 6v6.500l4 2.500",
};
const SAY = { passed: "passed", warned: "passed, a job that may fail did", failed: "failed", canceled: "canceled", manual: "waits for a manual step", queued: "waiting for a runner", running: "running" };

/** How it stands. Passed is the normal case and stays quiet. */
export const State = (props: { of: Status }) => (
  <span class="state" data-is={props.of} role="img" aria-label={SAY[props.of]} title={SAY[props.of]}>
    <Show when={props.of !== "running"} fallback={<svg viewBox="0 0 24 24"><circle cx="12" cy="12" r="8.500" /><path d="M12 3.500a8.500 8.500 0 018.500 8.500" /></svg>}>
      <svg viewBox="0 0 24 24"><path d={MARKS[props.of as keyof typeof MARKS]} /></svg>
    </Show>
  </span>
);
