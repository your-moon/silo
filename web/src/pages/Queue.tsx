import { createMemo, createSignal, For, Show } from "solid-js";
import { live } from "../api";
import { dayName, dur, hourName, plural, split, time } from "../format";
import { heat } from "../timeline";
import type { QueuePage, RunnerQueue } from "../types";
import type { PipelinesPage } from "../types";
import { Day, Page } from "../ui";
import { Week } from "./Week";

const DAY = 24;

export default function Queue() {
  const data = live<QueuePage>(() => "/api/v1/ui/queue");
  const week = live<PipelinesPage>(() => "/api/v1/ui/pipelines", "Key");
  const runners = createMemo(() => (data.v?.Runners ?? []).filter((r) => r.Known));
  const projects = createMemo(() => (data.v?.Projects ?? []).filter((p) => p.Known && p.TotalS >= 1));
  const most = () => projects()[0]?.TotalS || 1;
  return (
    <Page title="Queue" data={data}>
      <Show when={data.v!.AnyWait} fallback={<p class="empty">Queue times are not recorded yet. They start once silo is updated on the runner hosts.</p>}>
        <Show when={week.v}>{(w) => <Week page={w()} />}</Show>
        <div class="queue-top">
          <p>Each dot is an hour. Bigger means longer waits.</p>
          <div class="heat-key" aria-hidden="true"><span>no wait</span><For each={[0, 10, 60, 300, 900, 1800]}>{(s) => <i style={{ "--a": heat(s) }} title={dur(s)} />}</For><span>30m</span></div>
        </div>
        <For each={runners()}>{(r) => <Runner r={r} from={Date.parse(data.v!.From)} />}</For>
        <Show when={projects().length}>
          <section class="screen"><h2>Who waits</h2><p>Total time their jobs stood in line, last 7 days.</p>
          <ul class="who">
            <For each={projects()}>
              {(p) => (
                <li>
                  <a href={`/?q=${encodeURIComponent(p.Project)}&sort=waited`}>
                    <span class="pipe-name"><b>{split(p.Project)[0]}</b><span>{split(p.Project)[1]}</span></span>
                    <span class="who-bar" aria-hidden="true"><i class="w" style={{ width: `${(100 * p.TotalS) / most()}%` }} /></span>
                    <b class="who-n">{dur(p.TotalS)}</b>
                  </a>
                </li>
              )}
            </For>
          </ul></section>
        </Show>
      </Show>
    </Page>
  );
}

/** One runner's week: a row per day, a square per hour of the reader's clock. */
function Runner(props: { r: RunnerQueue; from: number }) {
  const at = (i: number) => props.from + i * 3600_000;
  const days = createMemo(() => {
    const out: { name: string; cells: (number | undefined)[] }[] = [];
    props.r.Hours.forEach((_, i) => {
      const name = dayName(at(i));
      if (out.at(-1)?.name !== name) out.push({ name, cells: Array(DAY).fill(undefined) });
      out.at(-1)!.cells[new Date(at(i)).getHours()] = i;
    });
    return out;
  });
  const worst = createMemo(() => props.r.Hours.reduce((b, h, i) => (h.P90S > (props.r.Hours[b]?.P90S ?? 0) ? i : b), 0));
  const [over, setOver] = createSignal(-1);
  const h = () => props.r.Hours[over()];
  return (
    <section class="screen rq">
      <div class="rq-say">
        <h3>{props.r.Runner}</h3>
        <p>{props.r.Host}</p>
        <dl>
          <div><dt>Total wait</dt><dd>{dur(props.r.TotalS)}</dd></div>
          <div><dt>1 in 10 waited over</dt><dd>{dur(props.r.P90S)}</dd></div>
          <Show when={props.r.Slots}><div title="Jobs this server runs at once, all its runners together"><dt>Slots on the server</dt><dd>{props.r.Slots}</dd></div></Show>
        </dl>
      </div>
      <div class="heat" onPointerLeave={() => setOver(-1)}>
        <div class="heat-x" aria-hidden="true"><span /><For each={Array.from({ length: DAY }, (_, i) => i)}>{(i) => <span>{i % 3 ? "" : String(i).padStart(2, "0")}</span>}</For></div>
        <For each={days()}>
          {(d) => (
            <div class="heat-row">
              <span><Day name={d.name} /></span>
              <For each={d.cells}>
                {(i) => {
                  const c = () => (i === undefined ? undefined : props.r.Hours[i]);
                  return (
                    <Show when={c()?.Jobs} fallback={<i data-off={i === undefined || undefined} />}>
                      <a href={`/?hour=${at(i!) / 1000}&sort=waited`} style={{ "--a": heat(c()!.P90S) }} data-worst={(i === worst() && c()!.P90S >= 60) || undefined}
                        aria-label={`${hourName(at(i!))}: ${plural(c()!.Jobs, "job")}, waited up to ${dur(c()!.P90S)}`} onPointerEnter={() => setOver(i!)} onFocus={() => setOver(i!)} />
                    </Show>
                  );
                }}
              </For>
            </div>
          )}
        </For>
        <p class="heat-say" aria-hidden="true">
          <Show when={h()} fallback={<>Worst: <b>{hourName(at(worst()))}</b>, when 1 in 10 jobs waited over <b>{dur(props.r.Hours[worst()]!.P90S)}</b></>}>
            {(v) => <><b>{hourName(at(over()))} to {time(at(over() + 1))}</b>, {plural(v().Jobs, "job")}, 1 in 10 waited over <b>{dur(v().P90S)}</b></>}
          </Show>
        </p>
      </div>
    </section>
  );
}
