import { createMemo, createSignal, For, Show } from "solid-js";
import { dur, plural, split, time, when, jobRef } from "../format";
import { rows, trace } from "../timeline";
import type { Holder, Pipeline, PipelineDetail, Point, Wait } from "../types";
import { Choice } from "../ui";
import { FULL, pct, SHORT } from "../load";

const LISTED = 5;
const CHOICES = 5;

/** Who held the slots while a job stood in line: a row per slot, a block per job. */
export function WhyWaited(props: { of: Wait[]; name?: (id: number) => string }) {
  const nameOf = (id: number) => props.name?.(id) || `#${id}`;
  const longest = createMemo(() => [...props.of].sort((a, b) => b.S - a.S));
  const [picked, pick] = createSignal("");
  const w = createMemo(() => longest().find((x) => String(x.JobID) === picked()) ?? longest()[0]!);
  const held = createMemo(() => w().Holders ?? []);
  const [over, setOver] = createSignal<Holder>();
  const rest = () => held().slice(LISTED).reduce((a, h) => a + h.HeldS, w().MoreS);
  const more = () => Math.max(0, held().length - LISTED) + w().More;
  return (
    <section class="why" aria-label="Why it waited">
      <h3>Why it waited<span>{dur(w().S)}</span></h3>
      <Show when={longest().length > 1}>
        <Choice label="Job" value={String(w().JobID)} of={longest().slice(0, CHOICES).map((x) => [String(x.JobID), `${nameOf(x.JobID)} ${dur(x.S)}`] as const)} set={pick} />
      </Show>
      <p>
        {w().Why}
        <Show when={w().Ahead}> {plural(w().Ahead, "job")} got a slot first<Show when={w().Later}>, {w().Later} of them queued after this one</Show>.</Show>
      </p>
      <Show when={held().length}>
        <div class="held" onPointerLeave={() => setOver(undefined)}>
          <For each={rows(held())}>
            {(r, i) => (
              <div class="held-row">
                <span>Slot {i() + 1}</span>
                <div>
                  <For each={r}>
                    {(h) => {
                      const width = () => (100 * (h.To - h.From)) / w().S;
                      return (
                        <a href={h.PipelineID ? `/?open=${h.PipelineID}` : undefined} data-same={h.Same || undefined} data-over={over()?.ID === h.ID || undefined} style={{ left: `${(100 * h.From) / w().S}%`, width: `${width()}%` }}
                          title={`${h.Project} ${h.Name || jobRef(h.ID)}, ${dur(h.HeldS)}`} onPointerEnter={() => setOver(h)} onFocus={() => setOver(h)}>
                          <Show when={width() > 14}><span>{split(h.Project)[0]}</span></Show>
                        </a>
                      );
                    }}
                  </For>
                </div>
              </div>
            )}
          </For>
          <div class="held-x" aria-hidden="true"><span>queued</span><span><Show when={over()}>{(h) => <>{split(h().Project)[0]} <b>{dur(h().HeldS)}</b></>}</Show></span><span>started</span></div>
        </div>
        <ol class="holders">
          <For each={held().slice(0, LISTED)}>
            {(h) => (
              <li data-over={over()?.ID === h.ID || undefined}>
                <a href={h.PipelineID ? `/?open=${h.PipelineID}` : h.Link || undefined}><b>{split(h.Project)[0]}</b> <span>{h.Name || jobRef(h.ID)}</span></a>
                <span>{h.Same ? "same pipeline" : h.Status === "success" ? "" : h.Status}</span>
                <b>{dur(h.HeldS)}</b>
              </li>
            )}
          </For>
          <Show when={more() > 0}><li><span>{plural(more(), "more job")}</span><span /><b>{dur(rest())}</b></li></Show>
        </ol>
      </Show>
    </section>
  );
}

const LINES = [
  { name: "CPU", of: (p: Point) => p.CPU, hot: Infinity },
  { name: "Memory", of: (p: Point) => p.Mem, hot: FULL },
  { name: "Waiting for CPU", of: (p: Point) => p.PCPU, hot: SHORT },
  { name: "Waiting for disk", of: (p: Point) => p.PIO, hot: SHORT },
];

/** What the servers did while the pipeline waited and ran, on the clock of the jobs above. */
export function Meanwhile(props: { d: PipelineDetail; p: Pipeline; x: (s: number) => number }) {
  const start = () => Date.parse(props.p.Start) / 1000;
  const gap = () => 3 * Math.max(60, (Date.parse(props.p.End) / 1000 - start()) / 240) + 20;
  return (
    <For each={props.d.Servers}>
      {(s) => {
        const of = () => s.Points ?? [];
        return (
          <section class="meanwhile" aria-label={`${s.Host} meanwhile`}>
            <h3>{s.Host} meanwhile</h3>
            <Show when={of().length} fallback={<p>{s.Since ? `Its load is recorded since ${when(s.Since)}, after this pipeline ran.` : "This server does not report its load yet."}</p>}>
              <Show when={of()[0]!.T - start() > 120 && s.Since && Date.parse(s.Since) / 1000 > start() + 120}><p>Recorded from {time(s.Since!)} on.</p></Show>
              <For each={LINES}>
                {(l) => {
                  const t = createMemo(() => trace(of(), l.of, (u) => props.x(Math.max(0, u - start())), gap()));
                  const top = createMemo(() => Math.max(...of().map(l.of)));
                  return (
                    <Show when={l.name !== "Waiting for disk" || top() >= 10}>
                      <div class="load" data-wait={l.hot === SHORT || undefined}>
                        <div class="load-head"><span>{l.name}</span><small>up to</small><b data-hot={top() >= l.hot || undefined}>{pct(top())}</b></div>
                        <div class="load-plot"><svg viewBox="0 0 1000 100" preserveAspectRatio="none" aria-hidden="true"><path class="area" d={t().area} /><path class="line" d={t().line} /></svg></div>
                      </div>
                    </Show>
                  );
                }}
              </For>
            </Show>
          </section>
        );
      }}
    </For>
  );
}
