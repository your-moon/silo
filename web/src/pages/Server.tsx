import { createMemo, createSignal, For, type JSX, Show } from "solid-js";
import { ago, dur, num, plural, size, split, time, when } from "../format";
import { FULL, pct, room, SHORT, trouble } from "../load";
import { trace } from "../timeline";
import type { Point, RunningJob, Server } from "../types";

export const RANGES = [["1", "1 hour"], ["24", "24 hours"], ["168", "7 days"]] as const;

/** The jobs in the slots now, and the slots nobody holds. */
export function Slots(props: { s: Server; tick: number }) {
  const free = () => Math.max(0, props.s.Slots - props.s.Running.length);
  const Job = (p: { j: RunningJob }): JSX.Element => (
    <a class="slot" href={p.j.PipelineID ? `/?open=${p.j.PipelineID}` : p.j.Link || undefined}>
      <span class="slot-name"><i class="live-dot" /><b>{split(p.j.Project)[0] || `job #${p.j.ID}`}</b></span>
      <span class="slot-time">{dur(p.j.RunS + props.tick)}</span>
      <span class="slot-sub">#{p.j.ID}<Show when={p.j.Runner}> on {p.j.Runner}</Show></span>
      <Show when={p.j.WaitS >= 10}><span class="slot-wait">waited {dur(p.j.WaitS)}</span></Show>
    </a>
  );
  return (
    <div class="slots">
      <For each={props.s.Running}>{(j) => <Job j={j} />}</For>
      <Show when={free() > 2} fallback={<For each={Array.from({ length: free() })}>{() => <div class="slot" data-free="">Free</div>}</For>}><div class="slot" data-free="">{free()} free</div></Show>
    </div>
  );
}

const CHARTS = [
  { key: "CPU", name: "CPU", of: (p: Point) => p.CPU },
  { key: "Mem", name: "Memory", of: (p: Point) => p.Mem },
  { key: "PCPU", name: "Waiting for CPU", of: (p: Point) => p.PCPU, wait: true },
  { key: "PIO", name: "Waiting for disk", of: (p: Point) => p.PIO, wait: true },
] as const;

/** Four charts on one clock and one scale, 0 to 100%. Pointing at one reads all four at that minute. */
export function Load(props: { s: Server; from: number; to: number; hours: number }) {
  const points = () => props.s.Points ?? [];
  const [at, setAt] = createSignal<number>();
  const span = () => props.to - props.from;
  const x = (t: number) => (100 * (t - props.from)) / span();
  const near = createMemo(() => {
    const t = at();
    if (t === undefined || !points().length) return undefined;
    const p = points().reduce((a, b) => (Math.abs(b.T - t) < Math.abs(a.T - t) ? b : a));
    return Math.abs(p.T - t) < span() / 20 ? p : undefined;
  });
  const shown = () => near() ?? props.s.Now ?? undefined;
  const move = (e: PointerEvent & { currentTarget: Element }) => {
    const r = e.currentTarget.getBoundingClientRect();
    setAt(props.from + ((e.clientX - r.left) / r.width) * span());
  };
  const gap = () => (props.hours === 1 ? 200 : props.hours === 24 ? 1800 : 3 * 3600);
  const note = (key: string, p: Point) =>
    key === "CPU" ? `${((p.CPU * props.s.Cores) / 100).toFixed(1)} of ${props.s.Cores} cores` :
    key === "Mem" ? `${size((p.Mem * props.s.MemB) / 100)} of ${size(props.s.MemB)}` :
    key === "PCPU" ? `load ${p.Load1.toFixed(1)}` : p.IOWait >= 1 ? `${pct(p.IOWait)} CPU idle for it` : "of the time";
  return (
    <div class="loads" onPointerLeave={() => setAt(undefined)}>
      <For each={CHARTS}>
        {(c) => {
          const t = createMemo(() => trace(points(), c.of, x, gap()));
          const hot = () => { const p = shown(); return !!p && (c.key === "Mem" ? p.Mem >= FULL : "wait" in c && c.of(p) >= SHORT); };
          return (
            <div class="load" data-wait={"wait" in c || undefined}>
              <div class="load-head"><span>{c.name}</span><Show when={shown()} fallback={<b>-</b>}>{(p) => <><b data-hot={hot() || undefined}>{pct(c.of(p()))}</b><small>{note(c.key, p())}</small></>}</Show></div>
              <div class="load-plot" onPointerMove={move}>
                <svg viewBox="0 0 1000 100" preserveAspectRatio="none" aria-hidden="true"><path class="area" d={t().area} /><path class="line" d={t().line} /></svg>
                <Show when={near()}>{(p) => <u style={{ left: `${x(p().T)}%` }} />}</Show>
              </div>
            </div>
          );
        }}
      </For>
      <div class="loads-x" aria-hidden="true">
        <span>{props.hours > 24 ? when(props.from * 1000) : time(props.from * 1000)}</span>
        <span>{near() ? (props.hours > 24 ? when(near()!.T * 1000) : time(near()!.T * 1000)) : ""}</span>
        <span>now</span>
      </div>
    </div>
  );
}

/** What uses the machine: programs by name, from the last minute. */
export function Procs(props: { s: Server }) {
  const top = () => Math.max(1, props.s.Cores);
  return (
    <div class="procs">
      <h3>Programs<span>last minute</span></h3>
      <Show when={props.s.Procs?.length} fallback={<p class="mut">Nothing above 0.05 cores or 200 MiB.</p>}>
        <table>
          <thead><tr><th>Name</th><th /><th class="n">Cores</th><th class="n">Memory</th></tr></thead>
          <tbody>
            <For each={props.s.Procs}>
              {(p) => (
                <tr><td class="proc-name">{p.name}<Show when={p.n > 1}><span class="mut"> ×{num(p.n)}</span></Show></td>
                  <td class="proc-bar"><i style={{ width: `${Math.min(100, (100 * p.cores) / top())}%` }} /></td>
                  <td class="n">{p.cores >= 0.05 ? p.cores.toFixed(1) : <span class="mut">0</span>}</td><td class="n">{size(p.mem)}</td></tr>
              )}
            </For>
          </tbody>
        </table>
      </Show>
    </div>
  );
}

export function Disks(props: { s: Server }) {
  const shown = () => (props.s.Disks ?? []).filter((d) => !d.Mount.startsWith("/boot"));
  return (
    <div class="procs">
      <h3>Disks</h3>
      <table>
        <thead><tr><th>Mount</th><th /><th class="n">Free</th><th class="n">Used</th></tr></thead>
        <tbody><For each={shown()}>{(d) => <tr><td class="proc-name">{d.Mount}</td><td class="proc-bar"><i data-hot={d.Pct >= FULL || undefined} style={{ width: `${d.Pct}%` }} /></td><td class="n">{size(d.Free)}</td><td class="n">{pct(d.Pct)}</td></tr>}</For></tbody>
      </table>
    </div>
  );
}

export const Specs = (props: { s: Server }) => (
  <Show when={props.s.Cores} fallback="No live data from this server yet: its silo is older than the pulse, or its timer does not run.">
    {plural(props.s.Cores, "core")}, {props.s.CPUModel.replace(/\((R|TM)\)/g, "").replace(/ CPU @.*/, "")}. {size(props.s.MemB)} of memory{props.s.SwapB ? "" : ", no swap"}. {props.s.OS}, up {ago(props.s.UpS)}.
  </Show>
);

/** One server in full. */
export function ServerCard(props: { s: Server; from: number; to: number; hours: number; tick: number; link?: boolean; brief?: boolean }) {
  const s = () => props.s;
  return (
    <section class="server" data-brief={props.brief || undefined} aria-label={s().Host}>
      <header>
        <div>
          <Show when={props.link}><h2><a href={`/hosts/${encodeURIComponent(s().Host)}`}>{s().Host}</a></h2></Show>
          <p><Specs s={s()} /></p>
        </div>
        <Show when={s().Pulse && !s().Fresh}><span class="badge" data-tone="danger">last heard {ago(s().AgeS)} ago</span></Show>
      </header>
      <For each={s().Notes}>{(n) => <p class="note">{n}</p>}</For>
      <Show when={s().Slots || s().Running.length}>
        <div class="server-say">
          <h3>{room(s())}</h3>
          <p>
            <Show when={s().Waiting > 0 && s().TakenS < 1800}>{plural(s().Waiting, "job")} stood behind the last one it took, {ago(s().TakenS)} ago. </Show>
            {num(s().Jobs24)} jobs in 24 h, {num(s().Failed24)} failed, {dur(s().WaitS24)} waited.
          </p>
        </div>
        <Slots s={s()} tick={props.tick} />
      </Show>
      <Show when={s().Pulse}>
        <Show when={trouble(s().Now)}>{(t) => <p class="trouble">{t()}</p>}</Show>
        <Load s={s()} from={props.from} to={props.to} hours={props.hours} />
      </Show>
      <Show when={!props.brief}><div class="server-two"><Show when={s().Now}><Procs s={s()} /></Show><Disks s={s()} /></div></Show>
    </section>
  );
}
