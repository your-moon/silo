import { createEffect, createMemo, createSignal, For, on, onCleanup, onMount, Show } from "solid-js";
import { live } from "../api";
import { ago, dayName, dur, hourName, num, plural, split, time, when } from "../format";
import { pct, SHORT } from "../load";
import { param, setParams } from "../router";
import { axis } from "../timeline";
import type { Job, Pipeline, PipelineDetail, PipelinesPage, Ran, ServersPage } from "../types";
import { Choice, Icon, Lag, Page, State } from "../ui";
import { Now } from "./Now";
import { Week } from "./Week";
import { Meanwhile, WhyWaited } from "./Why";

const SORTS = [["", "Newest"], ["slowest", "Slowest"], ["waited", "Longest wait"]] as const;
const WORTH = 10; // seconds: a shorter wait is no reason for anything

export default function Pipelines() {
  const [text, setText] = createSignal(param("q"));
  const url = () => {
    const q = new URLSearchParams();
    for (const k of ["q", "sort", "hour", "open"]) if (param(k)) q.set(k, param(k));
    return `/api/v1/ui/pipelines${q.size ? `?${q}` : ""}`;
  };
  // `open` only matters to the server on arrival; opening one must not ask again.
  const [asked, setAsked] = createSignal(url());
  createEffect(on([() => param("q"), () => param("sort"), () => param("hour")], () => setAsked(url()), { defer: true }));
  const data = live<PipelinesPage>(asked);
  const servers = live<ServersPage>(() => "/api/v1/ui/servers", "Host");

  let input!: HTMLInputElement;
  let timer = 0;
  const type = (v: string) => {
    setText(v);
    clearTimeout(timer);
    timer = window.setTimeout(() => setParams({ q: v.trim(), open: "" }), 180);
  };
  createEffect(on(() => param("q"), (q) => q !== text().trim() && setText(q), { defer: true }));

  // The pipeline a link points at may be older than the ones listed: by time it goes last, not first.
  const list = createMemo(() => {
    const ps = [...(data.v?.Pipelines ?? [])];
    return param("sort") ? ps : ps.sort((a, b) => Date.parse(b.End) - Date.parse(a.End));
  });
  const opened = createMemo(() => list().find((p) => String(p.ID) === param("open")));
  const open = (p: Pipeline | undefined) => {
    if (!p) return;
    const had = !!param("open");
    setParams({ open: String(p.ID) }, had ? "replace" : "push");
    queueMicrotask(() => document.getElementById(`p${p.ID}`)?.scrollIntoView({ block: "nearest" }));
  };
  const step = (d: 1 | -1) => {
    const at = list().findIndex((p) => String(p.ID) === param("open"));
    open(list()[at < 0 ? 0 : at + d]);
  };
  const close = () => {
    const id = param("open");
    setParams({ open: "" });
    document.getElementById(`p${id}`)?.focus({ preventScroll: true });
  };
  const keys = (e: KeyboardEvent) => {
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.key === "Escape" && param("open")) return close();
    if ((e.target as Element).closest("input,select,textarea,.week-plot")) return;
    const act = { "/": () => (input.focus(), input.select()), j: () => step(1), k: () => step(-1), ArrowDown: () => step(1), ArrowUp: () => step(-1) }[e.key];
    if (!act || (e.key.startsWith("Arrow") && !param("open"))) return;
    e.preventDefault();
    act();
  };
  onMount(() => addEventListener("keydown", keys));
  onCleanup(() => (removeEventListener("keydown", keys), clearTimeout(timer)));

  // A shared link opens its pipeline and brings it into view, once.
  let shown = false;
  createEffect(() => {
    if (!data.v || shown) return;
    shown = true;
    if (param("open")) queueMicrotask(() => document.getElementById(`p${param("open")}`)?.scrollIntoView({ block: "center" }));
  });

  // One scale for the whole list, so a long bar is a long pipeline.
  const top = createMemo(() => Math.max(60, ...list().map((p) => p.ActiveS)));
  const days = createMemo(() => {
    if (param("sort")) return [{ day: "", of: list() }];
    const out: { day: string; of: Pipeline[] }[] = [];
    for (const p of list()) {
      const day = dayName(p.End);
      if (out.at(-1)?.day !== day) out.push({ day, of: [] });
      out.at(-1)!.of.push(p);
    }
    return out;
  });

  return (
    <Page title="Pipelines" wide data={data} controls={<Show when={data.v}>{(v) => <Lag of={v().Fresh} />}</Show>}>
      <Show when={data.v!.Total} fallback={<p class="empty">No pipeline yet. They appear once a host with a gitlab-runner journal has been scanned.</p>}>
        <Now of={servers.v?.Servers ?? []} tick={servers.since()} />
        <Week page={data.v!} />
        <form class="tools" onSubmit={(e) => (e.preventDefault(), setParams({ q: text().trim(), open: "" }))}>
          <Choice label="Order" value={param("sort") as ""} of={SORTS} set={(v) => setParams({ sort: v })} />
          <Show when={param("hour")}>
            <button type="button" class="chip" onClick={() => setParams({ hour: "" })}>{hourName(Number(param("hour")) * 1000)}<Icon name="close" /><span class="vh">show every hour</span></button>
          </Show>
          <label class="find">
            <Icon name="search" /><span class="vh">Project, pipeline or job id</span>
            <input ref={input} type="search" value={text()} onInput={(e) => type(e.currentTarget.value)} placeholder="Project, pipeline or job" list="projects" spellcheck={false} autocomplete="off" />
            <Show when={!text()}><kbd aria-hidden="true">/</kbd></Show>
          </label>
          <datalist id="projects"><For each={data.v!.Projects}>{(p) => <option value={p.Name} />}</For></datalist>
        </form>
        <Show when={list().length} fallback={<p class="empty">No pipeline matches. <button type="button" class="text" onClick={() => setParams({ q: "", hour: "" })}>Show all</button></p>}>
          <div class="pipes" data-old={data.busy() || undefined}>
            <div class="pipe-head" aria-hidden="true"><span /><span>Pipeline</span><span /><span /><span>Waited</span><span>Total</span><span>Ago</span></div>
            <For each={days()}>
              {(d) => (
                <section class="day">
                  <Show when={d.day}>
                    <h2>{d.day}<span>{num(d.of.length)}</span><span class="day-wait">{dur(d.of.reduce((a, p) => a + p.WaitS, 0))} waiting</span></h2>
                  </Show>
                  <For each={d.of}>{(p) => <Row p={p} top={top()} on={param("open") === String(p.ID)} open={() => (param("open") === String(p.ID) ? close() : open(p))} />}</For>
                </section>
              )}
            </For>
          </div>
          <Show when={data.v!.Matching > list().length}>
            <p class="empty">The first {list().length} of {num(data.v!.Matching)}. Search for a project or pick an hour above to see others.</p>
          </Show>
        </Show>
      </Show>
      <Show when={opened()}>{(p) => <Peek p={p()} step={step} close={close} />}</Show>
    </Page>
  );
}

function Row(props: { p: Pipeline; top: number; on: boolean; open: () => void }) {
  const name = () => split(props.p.Project);
  const share = (s: number) => `${(100 * s) / props.top}%`;
  return (
    <button type="button" class="pipe" id={`p${props.p.ID}`} aria-expanded={props.on} onClick={props.open} title={props.p.Why}>
      <State failed={props.p.Failed} running={props.p.Running} />
      <span class="pipe-name"><b>{name()[0]}</b><span>{name()[1]}</span></span>
      <span class="pipe-id">#{props.p.ID}</span>
      <span class="pipe-bar" aria-hidden="true"><i class="w" style={{ width: share(props.p.WaitS) }} /><i class="r" style={{ width: share(props.p.RunS) }} /></span>
      <span class="pipe-wait" data-worth={props.p.WaitS >= WORTH || undefined}><Show when={props.p.WaitKnown} fallback="-">{props.p.WaitS >= 1 ? dur(props.p.WaitS) : <span class="vh">no wait</span>}</Show></span>
      <span class="pipe-dur">{dur(props.p.ActiveS)}</span>
      <span class="pipe-age">{props.p.Running ? "now" : ago((Date.now() - Date.parse(props.p.End)) / 1000)}</span>
    </button>
  );
}

/** The verdict on a pipeline, for someone who has five seconds. */
function verdict(p: Pipeline): [string, string] {
  const long = (p.Jobs ?? []).reduce((a, j) => (j.RunS > a.RunS ? j : a), p.Jobs![0]!);
  const pct = Math.round((100 * p.WaitS) / (p.ActiveS || 1));
  const cut = (p.Jobs ?? []).find((j) => j.FailureReason.includes("timeout"));
  if (p.Running) return [`Running, ${dur(p.ActiveS)} so far`, p.WaitS >= WORTH ? `${dur(p.WaitS)} of that in line for ${p.WaitedFor}.` : "It hardly waited."];
  if (!p.WaitKnown) return [`Ran for ${dur(p.RunS)}`, "How long its jobs queued was not recorded."];
  if (p.WaitS >= WORTH && pct >= 50) return [`${pct}% of this was waiting`, `${dur(p.WaitS)} in line for ${p.WaitedFor}, then ${dur(p.RunS)} of work.`];
  if (cut) return [`A job timed out after ${dur(cut.RunS)}`, `Job #${cut.ID} on ${cut.Runner} was stopped at its limit.${p.WaitS >= WORTH ? ` The pipeline also waited ${dur(p.WaitS)}.` : ""}`];
  const wait = p.WaitS >= WORTH ? ` It also waited ${dur(p.WaitS)} for ${p.WaitedFor}.` : " It hardly waited.";
  if ((p.Jobs?.length ?? 0) > 1 && long.RunS >= 0.6 * p.ActiveS) return [`One job took ${dur(long.RunS)}`, `Job #${long.ID} ran for most of the ${dur(p.ActiveS)}.${wait}`];
  return [`Ran for ${dur(p.RunS)}`, `${plural(p.Jobs?.length ?? 0, "job")}.${wait}`];
}

function Peek(props: { p: Pipeline; step: (d: 1 | -1) => void; close: () => void }) {
  const ax = createMemo(() => axis(props.p.Segs ?? []));
  const say = () => verdict(props.p);
  const more = live<PipelineDetail>(() => `/api/v1/ui/pipelines/${props.p.ID}`);
  const detail = () => (more.v?.ID === props.p.ID ? more.v : undefined);
  const ran = (id: number) => detail()?.Ran.find((r) => r.JobID === id);
  /** Its longest job, when the server had too little CPU for it: then a free runner would not have helped. */
  const starved = () => {
    const long = (props.p.Jobs ?? []).reduce((a, j) => (j.RunS > a.RunS ? j : a), props.p.Jobs![0]!);
    const r = ran(long.ID);
    return r && r.PCPU >= SHORT && props.p.RunS > props.p.WaitS ? { ...r, host: long.Host } : undefined;
  };
  return (
    <aside class="peek" aria-label={`Pipeline ${props.p.ID}`}>
      <header>
        <State failed={props.p.Failed} running={props.p.Running} />
        <span class="peek-name"><b>{split(props.p.Project)[0]}</b> <span>#{props.p.ID}</span></span>
        <button type="button" class="icon" onClick={() => props.step(-1)} title="Previous (K)"><Icon name="up" /><span class="vh">Previous pipeline</span></button>
        <button type="button" class="icon" onClick={() => props.step(1)} title="Next (J)"><Icon name="down" /><span class="vh">Next pipeline</span></button>
        <button type="button" class="icon" onClick={props.close} title="Close (Esc)"><Icon name="close" /><span class="vh">Close</span></button>
      </header>
      <div class="peek-in">
        <div class="verdict">
          <h2>{say()[0]}</h2>
          <p>{say()[1]}</p>
          <Show when={starved()}>{(r) => <p>{r().host} was short of CPU: while job #{r().JobID} ran, work stood in line for a core {pct(r().PCPU)} of the time.</p>}</Show>
        </div>
        <dl class="sum">
          <div><dt><i class="w" />Waiting</dt><dd>{props.p.WaitKnown ? dur(props.p.WaitS) : "-"}</dd></div>
          <div><dt><i class="r" />Running</dt><dd>{dur(props.p.RunS)}</dd></div>
          <Show when={props.p.IdleS >= 1}><div title="A manual step, a retry, or a job on a runner Silo does not see"><dt><i class="z" />Nothing to run</dt><dd>{dur(props.p.IdleS)}</dd></div></Show>
        </dl>
        <Show when={detail()?.Waits.length}><WhyWaited of={detail()!.Waits} /></Show>
        <h3>Jobs<span>{props.p.Jobs?.length ?? 0}</span></h3>
        <div class="lanes">
          <div class="lane-axis" aria-hidden="true"><For each={ax().ticks}>{(t) => <i style={{ left: `${t.x}%` }}><span>{t.label ? dur(t.label) : "0"}</span></i>}</For></div>
          <ol><For each={props.p.Jobs}>{(j) => <Lane j={j} x={ax().x} gaps={ax().gaps} ran={ran(j.ID)} />}</For></ol>
        </div>
        <Show when={detail()}>{(d) => <Meanwhile d={d()} p={props.p} x={ax().x} />}</Show>
        <dl class="props">
          <div><dt>Project</dt><dd><button type="button" class="text" onClick={() => setParams({ q: props.p.Project, open: "" })}>{props.p.Project}</button></dd></div>
          <div><dt>Started</dt><dd>{when(props.p.Start)}</dd></div>
          <div><dt>Ended</dt><dd>{props.p.Running ? "still running" : dayName(props.p.Start) === dayName(props.p.End) ? time(props.p.End) : when(props.p.End)}</dd></div>
          <Show when={props.p.Link}><div><dt>GitLab</dt><dd><a href={props.p.Link} target="_blank" rel="noreferrer">Open pipeline<Icon name="out" /></a></dd></div></Show>
        </dl>
      </div>
    </aside>
  );
}

function Lane(props: { j: Job; x: (s: number) => number; gaps: { x: number; w: number; s: number }[]; ran?: Ran }) {
  const q = () => props.x(props.j.Q);
  const s = () => props.x(props.j.S);
  const e = () => props.x(props.j.E);
  return (
    <li>
      <div class="lane-text">
        <Show when={props.j.Link} fallback={<b>#{props.j.ID}</b>}><a href={props.j.Link} target="_blank" rel="noreferrer">#{props.j.ID}</a></Show>
        <span>{props.j.Runner}</span>
        <Show when={props.j.Failed}><em>{props.j.FailureReason || "failed"}</em></Show>
        <Show when={(props.ran?.PCPU ?? 0) >= SHORT}><span class="hot" title={`While it ran, work on ${props.j.Host} stood in line for a core ${pct(props.ran!.PCPU)} of the time`}>short of CPU</span></Show>
        <span class="lane-n">
          <Show when={props.j.WaitKnown && props.j.WaitS >= 1}><span data-worth={props.j.WaitS >= WORTH || undefined}>{dur(props.j.WaitS)}<Show when={props.j.QueueSize > 1}> behind {num(props.j.QueueSize - 1)}</Show></span></Show>
          <b>{dur(props.j.RunS)}</b>
        </span>
      </div>
      <div class="lane" role="img" aria-label={`${props.j.WaitKnown ? `waited ${dur(props.j.WaitS)}, ` : ""}ran ${dur(props.j.RunS)}${props.j.Failed ? ", failed" : ""}`}>
        <For each={props.gaps}>{(g) => <u style={{ left: `${g.x}%`, width: `${g.w}%` }} title={`${dur(g.s)} with nothing to run`} />}</For>
        <Show when={props.j.WaitS > 0}><i class="w" style={{ left: `${q()}%`, width: `${s() - q()}%` }} /></Show>
        <i class="r" data-failed={props.j.Failed || undefined} data-live={props.j.Running || undefined} style={{ left: `${s()}%`, width: `${e() - s()}%` }} />
      </div>
    </li>
  );
}
