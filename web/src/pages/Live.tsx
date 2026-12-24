import { createMemo, For, Show } from "solid-js";
import { ago, dur, split, time, jobRef } from "../format";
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
                      aria-label={`${j.Project} ${j.Name || jobRef(j.ID)}, ${dur(j.To - j.From)}`}>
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
