import { createMemo, createSignal, For, Show } from "solid-js";
import { dayName, dur, hourName, num, plural } from "../format";
import { param, setParams } from "../router";
import type { PipelinesPage } from "../types";
import { Day } from "../ui";

/** The week in one look: how long jobs waited and ran in every hour. An hour is a button that narrows the list to it. */
export function Week(props: { page: PipelinesPage }) {
  const hours = () => props.page.Hours ?? [];
  const at = (i: number) => Date.parse(props.page.From) + i * 3600_000;
  const sum = createMemo(() => hours().reduce((a, h) => ({ wait: a.wait + h.WaitS, run: a.run + h.RunS, jobs: a.jobs + h.Jobs }), { wait: 0, run: 0, jobs: 0 }));
  const top = createMemo(() => Math.max(1, ...hours().map((h) => h.WaitS + h.RunS)));
  const worst = createMemo(() => hours().reduce((b, h, i) => (h.WaitS > (hours()[b]?.WaitS ?? 0) ? i : b), 0));
  const [over, setOver] = createSignal(-1);
  const picked = () => (param("hour") ? Math.round((Number(param("hour")) * 1000 - at(0)) / 3600_000) : -1);
  const days = createMemo(() => {
    const out: { name: string; from: number; n: number }[] = [];
    hours().forEach((_, i) => {
      const name = dayName(at(i));
      if (out.at(-1)?.name === name) out.at(-1)!.n++;
      else out.push({ name, from: i, n: 1 });
    });
    return out;
  });
  const pick = (i: number) => setParams({ hour: i === picked() ? "" : String(at(i) / 1000), open: "" });

  let plot!: HTMLDivElement;
  const point = (e: PointerEvent) => {
    const r = plot.getBoundingClientRect();
    setOver(Math.max(0, Math.min(hours().length - 1, Math.floor(((e.clientX - r.left) / r.width) * hours().length))));
  };
  const key = (e: KeyboardEvent) => {
    const d = e.key === "ArrowRight" ? 1 : e.key === "ArrowLeft" ? -1 : 0;
    if (d) setOver((i) => Math.max(0, Math.min(hours().length - 1, (i < 0 ? hours().length : i) + d)));
    else if ((e.key === "Enter" || e.key === " ") && over() >= 0) pick(over());
    else return;
    e.preventDefault();
  };
  const h = () => hours()[over()];

  return (
    <section class="screen week" aria-labelledby="week">
      <div class="week-say">
        <h2 id="week">
          <Show when={props.page.AnyWait} fallback={<><b>{dur(sum().run)}</b> of jobs this week</>}><b data-hot="">{dur(sum().wait)}</b> lost waiting for a runner</Show>
        </h2>
        <p>
          <Show when={props.page.AnyWait} fallback="Queue times are not recorded yet. They start once silo is updated on the runner hosts.">
            {num(sum().jobs)} jobs ran for {dur(sum().run)} in the last 7 days. The worst hour was{" "}
            <button type="button" class="text" onClick={() => pick(worst())}>{hourName(at(worst()))}</button>.
          </Show>
        </p>
      </div>
      <div class="week-key" aria-hidden="true"><span><i class="w" />Waiting</span><span><i class="r" />Running</span></div>
      <div ref={plot} class="week-plot" tabindex="0" role="group" aria-label="Waiting and running time by hour. Arrow keys read the hours, Enter lists the pipelines of one."
        onPointerMove={point} onPointerLeave={() => setOver(-1)} onBlur={() => setOver(-1)} onKeyDown={key} onClick={() => over() >= 0 && pick(over())}>
        <For each={days()}>{(d) => <u style={{ left: `${(100 * d.from) / hours().length}%` }} />}</For>
        <For each={hours()}>
          {(v, i) => (
            <span data-on={i() === picked() || undefined} data-over={i() === over() || undefined} data-dim={(picked() >= 0 && i() !== picked()) || undefined}>
              <i class="w" style={{ height: `${(100 * v.WaitS) / top()}%` }} /><i class="r" style={{ height: `${(100 * v.RunS) / top()}%` }} />
            </span>
          )}
        </For>
        <Show when={h()}>
          {(v) => (
            <div class="tip" role="status" data-left={over() > hours().length / 2 || undefined} style={{ left: `${(100 * (over() + 0.5)) / hours().length}%` }}>
              <b>{hourName(at(over()))}</b>
              <Show when={v().WaitS + v().RunS >= 1} fallback={<small>No jobs</small>}>
                <span><i class="w" />Waiting<b>{dur(v().WaitS)}</b></span>
                <span><i class="r" />Running<b>{dur(v().RunS)}</b></span>
                <small>{plural(v().Jobs, "job")} started</small>
              </Show>
            </div>
          )}
        </Show>
      </div>
      <div class="week-x" aria-hidden="true"><For each={days()}>{(d) => <span style={{ width: `${(100 * d.n) / hours().length}%` }}><Show when={d.n >= 14 || d.name === "Today"}><Day name={d.name} /></Show></span>}</For></div>
    </section>
  );
}
