import { createMemo, createSignal, For, Show } from "solid-js";
import { ago, dur, plural, split, time } from "../format";
import { FULL, pct, room, SHORT, trouble } from "../load";
import { rows } from "../timeline";
import type { Recent, Server } from "../types";

const HOUR = 3600;
const STEP = 600; // seconds between two marks
const LINE = 24; // jobs in line drawn one by one

export type Over = { host: string; j: Recent };

/** The slots of one server over the last hour, a row per slot, and the jobs in line right of now. */
export function Tracks(props: { s: Server; now: number; size?: "mid" | "thin"; over?: Over; point: (o: Over | undefined) => void }) {
  const x = (t: number) => (100 * (t - (props.now - HOUR))) / HOUR;
  const jobs = createMemo(() => props.s.Recent.map((j) => (j.Running ? { ...j, To: props.now } : j)).filter((j) => j.To > props.now - HOUR));
  const slots = createMemo(() => {
    const r = rows(jobs(), 5);
    while (r.length < props.s.Slots) r.push([]);
    return r;
  });
  const waiting = () => (inLine(props.s) ? props.s.Waiting : 0);
  return (
    <div class="tracks" data-size={props.size}>
      <div class="tracks-in">
        <For each={slots()}>
          {(r) => (
            <div class="track">
              <For each={r}>
                {(j) => {
                  const left = () => Math.max(0, x(j.From));
                  const w = () => x(j.To) - left();
                  const at = { host: props.s.Host, j };
                  return (
                    <a class="tape" data-is={j.Running ? "running" : j.Failed ? "failed" : j.Canceled ? "canceled" : undefined} data-over={props.over?.j.ID === j.ID || undefined}
                      href={j.PipelineID ? `/?open=${j.PipelineID}` : undefined} style={{ left: `${left()}%`, width: `${w()}%` }} onPointerEnter={() => props.point(at)} onFocus={() => props.point(at)}
                      aria-label={`${j.Project} ${j.Name || `#${j.ID}`}, ${dur(j.To - j.From)}`}>
                      <Show when={w() > 7}><span><b>{split(j.Project)[0]}</b><Show when={w() > 14}> {j.Name}</Show></span></Show>
                    </a>
                  );
                }}
              </For>
            </div>
          )}
        </For>
      </div>
      <div class="line" title={waiting() ? `Counted when the runner last took a job, ${ago(props.s.TakenS)} ago` : undefined}>
        <For each={Array.from({ length: Math.min(LINE, waiting()) })}>{() => <i />}</For>
        <Show when={waiting() > LINE}><b>+{waiting() - LINE}</b></Show>
      </div>
    </div>
  );
}

/** Marks every ten minutes of the clock, for the tracks above it. */
export function Clock(props: { now: number }) {
  const marks = () => {
    const first = Math.ceil((props.now - HOUR) / STEP) * STEP;
    return Array.from({ length: 6 }, (_, i) => first + i * STEP).filter((t) => props.now - t > 200);
  };
  return (
    <div class="clock" aria-hidden="true">
      <div><For each={marks()}>{(t) => <span style={{ left: `${(100 * (t - (props.now - HOUR))) / HOUR}%` }}>{time(t * 1000)}</span>}</For></div>
      <span class="head"><b>{time(props.now * 1000)}</b></span>
    </div>
  );
}

/** Whether the count of jobs in line still says something: it is as old as the last job the runner took. */
export const inLine = (s: Server) => s.Waiting > 0 && s.TakenS < 1800 && s.Running.length >= s.Slots;

/** The CPU of the hour as a waveform, a beat per minute; amber where work stood in line for a core or the disk. */
function Wave(props: { s: Server; now: number }) {
  const beats = () => (props.s.Points ?? []).map((p) => ({ x: 60 - (props.now - p.T) / 60, h: Math.max(3, Math.min(100, p.CPU)), hot: Math.max(p.PCPU, p.PIO) >= SHORT || p.Mem >= FULL })).filter((b) => b.x >= 0);
  return (
    <div class="wave">
      <svg viewBox="0 0 60 100" preserveAspectRatio="none" role="img" aria-label={`CPU of ${props.s.Host} in the last hour`}>
        <For each={beats()}>{(b) => <rect x={b.x - 0.68} width="0.560" y={50 - b.h / 2} height={b.h} rx="0.200" data-hot={b.hot || undefined} />}</For>
      </svg>
    </div>
  );
}

/** What the servers do at this moment and did in the last hour: would my job start, and what is in its way. */
export function LiveDeck(props: { of: Server[]; to: string; tick: number }) {
  const shown = () => props.of.filter((s) => s.Fresh && (s.Slots || s.Running.length));
  const now = () => Date.parse(props.to) / 1000 + props.tick;
  const [over, setOver] = createSignal<Over>();
  const sum = createMemo(() => shown().reduce((a, s) => ({ slots: a.slots + s.Slots, busy: a.busy + s.Running.length, line: a.line + (inLine(s) ? s.Waiting : 0) }), { slots: 0, busy: 0, line: 0 }));
  /** Many slots get thin tracks, so the list below stays in sight. */
  const size = () => (sum().slots <= 4 ? undefined : sum().slots <= 10 ? "mid" : "thin");
  const Dial = (p: { name: string; v: number; hot: boolean }) => <span data-hot={p.hot || undefined}>{p.name} <b>{pct(p.v)}</b></span>;
  return (
    <Show when={shown().length}>
      <section class="screen live" aria-label="Servers now" onPointerLeave={() => setOver(undefined)}>
        <header>
          <p class="big"><b>{sum().busy}</b><small>of {sum().slots} slots busy</small></p>
          <p class="big" data-hot={sum().line > 0 || undefined}><b>{sum().line}</b><small>{sum().line === 1 ? "job" : "jobs"} in line</small></p>
          <p class="readout" aria-live="off">
            <Show when={over()} fallback="Last hour. Point at a job to read it, press it to open its pipeline.">
              {(o) => <><b>{split(o().j.Project)[0]} {o().j.Name}</b> #{o().j.ID} on {o().host}<br />{o().j.Running ? "running for" : o().j.Failed ? "failed after" : o().j.Canceled ? "canceled after" : "ran"} {dur((o().j.Running ? now() : o().j.To) - o().j.From)}<Show when={o().j.WaitS >= 1}>, <span class="hot">waited {dur(o().j.WaitS)}</span></Show></>}
            </Show>
          </p>
        </header>
        <For each={shown()}>
          {(s) => (
            <div class="live-row">
              <a class="live-name" href={`/hosts/${encodeURIComponent(s.Host)}`} title={trouble(s.Now) || "Nothing holds this server back"}>
                <b>{s.Host}</b>
                <small data-hot={inLine(s) || undefined}>{inLine(s) ? `${plural(s.Waiting, "job")} in line` : room(s)}</small>
                <Show when={s.Now}>{(p) => <small><Dial name="cpu" v={p().CPU} hot={p().PCPU >= SHORT} /> <Dial name="mem" v={p().Mem} hot={p().Mem >= FULL} /><Show when={p().PIO >= SHORT}> <Dial name="disk wait" v={p().PIO} hot /></Show></small>}</Show>
              </a>
              <div class="live-plot"><Tracks s={s} now={now()} size={size()} over={over()} point={setOver} /><Wave s={s} now={now()} /></div>
            </div>
          )}
        </For>
        <Clock now={now()} />
      </section>
    </Show>
  );
}
