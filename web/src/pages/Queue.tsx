import { createMemo, createSignal, For, Show } from "solid-js";
import { live } from "../api";
import { dur, num, plural, when } from "../format";
import { niceMax } from "../timeline";
import type { QueuePage, RunnerQueue } from "../types";
import { Lag, Page, Section, Table } from "../ui";

const LINES = 5; // runners drawn as lines; more cannot be told apart

export default function Queue() {
  const data = live<QueuePage>(() => "/api/v1/ui/queue");
  return (
    <Page title="Queue" data={data} sub={<>Where jobs wait for a runner, and when. <Show when={data.v}>{(v) => <Lag of={v().Fresh} />}</Show></>}>
      <Show when={data.v!.Jobs} fallback={<p class="empty">No job yet. Waits appear once a host with a gitlab-runner journal has been scanned.</p>}>
        <Show when={data.v!.AnyWait} fallback={<p class="empty">Queue times are not recorded yet. They start after silo is updated on the runner hosts; jobs already on record have none.</p>}>
          <Runners page={data.v!} />
          <Section id="whose" title="Whose jobs wait" lede="Over the last 7 days, the longest total wait first.">
            <Table drop="2 3" heads={["Project", "Jobs>", "p50 wait>", "p90 wait>", "Total wait>", "Mostly for"]}>
              <tbody>
                <For each={data.v!.Projects?.filter((p) => p.Known)}>
                  {(p) => (
                    <tr>
                      <td class="main"><a href={`/?q=${encodeURIComponent(p.Project)}&sort=waited`}>{p.Project}</a></td>
                      <td class="n q">{num(p.Jobs)}</td><td class="n">{dur(p.P50S)}</td><td class="n">{dur(p.P90S)}</td><td class="n main">{dur(p.TotalS)}</td>
                      <td class="q nw">{p.TotalS ? p.Runner : ""}</td>
                    </tr>
                  )}
                </For>
              </tbody>
            </Table>
          </Section>
        </Show>
      </Show>
    </Page>
  );
}

function Runners(props: { page: QueuePage }) {
  const runners = createMemo(() => (props.page.Runners ?? []).filter((r) => r.Known));
  const drawn = createMemo(() => runners().slice(0, LINES));
  const hours = () => drawn()[0]?.Hours.length ?? 0;
  const top = createMemo(() => niceMax(Math.max(1, ...drawn().flatMap((r) => r.Hours.map((h) => h.P90S)))));
  const [at, setAt] = createSignal(-1);
  const [lit, setLit] = createSignal(-1);
  const x = (i: number) => (100 * (i + 0.5)) / hours();
  const y = (s: number) => 100 * (1 - s / top());
  const hour = (i: number) => new Date(Date.parse(props.page.From) + i * 3600_000);
  let plot!: HTMLDivElement;
  const point = (e: PointerEvent) => {
    const r = plot.getBoundingClientRect();
    setAt(Math.max(0, Math.min(hours() - 1, Math.floor(((e.clientX - r.left) / r.width) * hours()))));
  };
  const key = (e: KeyboardEvent) => {
    const d = e.key === "ArrowRight" ? 1 : e.key === "ArrowLeft" ? -1 : 0;
    if (!d) return;
    e.preventDefault();
    setAt((i) => Math.max(0, Math.min(hours() - 1, (i < 0 ? hours() : i) + d)));
  };
  return (
    <Section id="where" title="Where jobs wait" lede="p90 wait by the hour: nine jobs in ten waited less. Drawn for the runners with the most waiting; a line breaks where a runner took no job.">
      <div class="wait">
        <div class="wait-y" aria-hidden="true"><span>{dur(top())}</span><span>{dur(top() / 2)}</span><span>0</span></div>
        <div ref={plot} class="wait-plot" tabindex="0" role="group" aria-label={`Queue wait by hour, last ${hours()} hours. Left and right arrows read the hours.`}
          onPointerMove={point} onPointerLeave={() => setAt(-1)} onKeyDown={key} onBlur={() => setAt(-1)}>
          <svg viewBox="0 0 100 100" preserveAspectRatio="none" aria-hidden="true">
            <line class="grid" x1="0" x2="100" y1="50" y2="50" />
            <For each={drawn()}>{(r, i) => <path class="wl" data-s={i()} data-dim={(lit() >= 0 && lit() !== i()) || undefined} d={linePath(r, x, y)} />}</For>
            <Show when={at() >= 0}><line class="cross" x1={x(at())} x2={x(at())} y1="0" y2="100" /></Show>
          </svg>
          <Show when={at() >= 0}>
            <div class="tip" role="status" data-left={at() > hours() / 2 || undefined} style={{ left: `${x(at())}%` }}>
              <b>{when(hour(at()))}</b>
              <For each={drawn()}>
                {(r, i) => <Show when={r.Hours[at()]?.Jobs}><span><i class="sw" data-s={i()} />{r.Runner}<b>{dur(r.Hours[at()]!.P90S)}</b><small>{plural(r.Hours[at()]!.Jobs, "job")}</small></span></Show>}
              </For>
              <Show when={!drawn().some((r) => r.Hours[at()]?.Jobs)}><span class="mut">no job started</span></Show>
            </div>
          </Show>
        </div>
        <div class="wait-x" aria-hidden="true"><span>{when(hour(0))}</span><span>{when(hour(Math.floor(hours() / 2)))}</span><span>now</span></div>
      </div>
      <Table drop="2 3 4" heads={["Runner", "Host", "Jobs, 7 d>", "p50 wait>", "p90 wait>", "Total wait>", "Most at once>"]}>
        <tbody onPointerLeave={() => setLit(-1)}>
          <For each={runners()}>
            {(r, i) => (
              <tr onPointerEnter={() => setLit(i() < LINES ? i() : -1)}>
                <td class="main nw"><i class="sw" data-s={i() < LINES ? i() : undefined} />{r.Runner}</td>
                <td class="q nw">{r.Host}</td><td class="n q">{num(r.Jobs)}</td><td class="n">{dur(r.P50S)}</td><td class="n">{dur(r.P90S)}</td>
                <td class="n main">{dur(r.TotalS)}</td><td class="n q">{r.Peak}</td>
              </tr>
            )}
          </For>
        </tbody>
      </Table>
      <p>“Most at once” is the most jobs the runner was seen running together. If it always sits at the runner's own limit while jobs wait, the runner is what they wait for.</p>
    </Section>
  );
}

/** The line of one runner, broken over hours in which it took no job; a lone hour is drawn as a short dash. */
function linePath(r: RunnerQueue, x: (i: number) => number, y: (s: number) => number): string {
  let d = "";
  let on = false;
  r.Hours.forEach((h, i) => {
    if (!h.Jobs) return void (on = false);
    const alone = !on && !r.Hours[i + 1]?.Jobs;
    d += `${on ? "L" : "M"}${x(i).toFixed(2)} ${y(h.P90S).toFixed(2)}${alone ? "h.6" : ""}`;
    on = true;
  });
  return d;
}
