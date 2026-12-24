import { createEffect, For, type JSX, type ParentProps, Show } from "solid-js";
import { ago } from "./format";
import type { Alert, Chart, Fresh, Meter, Tone } from "./types";

type Live = { v?: object; error: () => string; busy: () => boolean };

/** The frame of a page: title, what it is, controls; then the content once there is some. */
export function Page(props: ParentProps<{ title: string; doc?: string; sub?: JSX.Element; controls?: JSX.Element; data: Live; missing?: string }>) {
  createEffect(() => (document.title = `${props.doc ?? props.title} · Silo`));
  return (
    <div class="inner" aria-busy={props.data.busy()}>
      <header class="head">
        <div>
          <h1>{props.title}</h1>
          <Show when={props.sub}><p>{props.sub}</p></Show>
        </div>
        {props.controls}
      </header>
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

/** How far behind the runners the page is: hosts are scanned every 15 minutes, so the newest jobs may not be here yet. */
export const Lag = (props: { of: Fresh }) => (
  <>
    Runners last read {ago(props.of.ReadS)} ago<For each={props.of.Late}>{(l) => <>, <span class="warn">{l.Host} not for {ago(l.S)}</span></>}</For>.
  </>
);
