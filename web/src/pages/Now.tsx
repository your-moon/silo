import { For, Show } from "solid-js";
import { ago, dur, plural, split } from "../format";
import type { Server } from "../types";
import { FULL, pct, room, SHORT, trouble } from "../load";

/** What the servers do at this moment, one line each: would my job start, and on what kind of machine. */
export function Now(props: { of: Server[]; tick: number }) {
  const shown = () => props.of.filter((s) => s.Fresh && (s.Slots || s.Running.length));
  const Stat = (p: { name: string; v: number; hot: boolean }) => (
    <span class="stat" data-hot={p.hot || undefined}><span>{p.name}</span><b>{pct(p.v)}</b><i><i style={{ width: `${Math.min(100, p.v)}%` }} /></i></span>
  );
  return (
    <Show when={shown().length}>
      <section class="nows" aria-label="Servers now">
        <For each={shown()}>
          {(s) => (
            <div class="now-row">
              <a class="now-name" href={`/hosts/${encodeURIComponent(s.Host)}`}>
                <b>{s.Host}</b>
                <span><Show when={s.Waiting > 0 && s.TakenS < 1800 && s.Running.length >= s.Slots} fallback={room(s)}>All taken, <span class="hot" title={`Counted when the runner last took a job, ${ago(s.TakenS)} ago`}>{plural(s.Waiting, "job")} in line</span></Show></span>
              </a>
              <div class="pills">
                <For each={s.Running}>
                  {(j) => (
                    <a class="pill" href={j.PipelineID ? `/?open=${j.PipelineID}` : j.Link || undefined} title={`${j.Project} #${j.ID} on ${j.Runner}${j.WaitS >= 10 ? `, waited ${dur(j.WaitS)}` : ""}`}>
                      <i class="live-dot" /><b>{split(j.Project)[0] || `#${j.ID}`}</b><span>{dur(j.RunS + props.tick)}</span>
                    </a>
                  )}
                </For>
                <Show when={s.Slots > s.Running.length}><span class="pill" data-free="">{s.Slots - s.Running.length} free</span></Show>
              </div>
              <Show when={s.Now}>
                {(p) => (
                  <a class="stats" href={`/hosts/${encodeURIComponent(s.Host)}`} title={trouble(p()) || "Nothing holds this server back"}>
                    <Stat name="CPU" v={p().CPU} hot={false} />
                    <Stat name="Memory" v={p().Mem} hot={p().Mem >= FULL} />
                    <Show when={p().PIO > p().PCPU} fallback={<Stat name="Waiting for CPU" v={p().PCPU} hot={p().PCPU >= SHORT} />}><Stat name="Waiting for disk" v={p().PIO} hot={p().PIO >= SHORT} /></Show>
                  </a>
                )}
              </Show>
            </div>
          )}
        </For>
      </section>
    </Show>
  );
}
