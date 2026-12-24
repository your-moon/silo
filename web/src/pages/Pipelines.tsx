import { createEffect, createMemo, createSignal, For, on, onCleanup, onMount, Show } from "solid-js";
import { live } from "../api";
import { named, started, track } from "../changes";
import { ago, dayName, dur, hourName, num, plural, split, time, when } from "../format";
import { pct, SHORT } from "../load";
import { param, setParams } from "../router";
import { axis } from "../timeline";
import type { Change, Job, Pipeline, PipelineDetail, PipelinesPage, Ran, ServersPage } from "../types";
import { Choice, Icon, Lag, Page, State } from "../ui";
import { LiveDeck } from "./Live";
import { Week } from "./Week";
import { Meanwhile, WhyWaited } from "./Why";

const SORTS = [["", "Newest"], ["slowest", "Slowest"], ["waited", "Longest wait"]] as const;
const WORTH = 10; // seconds: a shorter wait is no reason for anything
const LINES = 4; // pipelines of one change drawn in the list, the newest ones

const holds = (c: Change, id: string) => !!id && c.Pipelines.some((p) => String(p.ID) === id);

export default function Pipelines() {
  const [text, setText] = createSignal(param("q"));
  const url = () => {
    const q = new URLSearchParams();
    for (const k of ["q", "sort", "hour", "open"]) if (param(k)) q.set(k, param(k));
    return `/api/v1/ui/pipelines${q.size ? `?${q}` : ""}`;
  };
  // `open` only matters to the server when the list does not hold it: a link from elsewhere on the page may.
  const [asked, setAsked] = createSignal(url());
  createEffect(on([() => param("q"), () => param("sort"), () => param("hour")], () => setAsked(url()), { defer: true }));
  const data = live<PipelinesPage>(asked, "Key");
  const servers = live<ServersPage>(() => "/api/v1/ui/servers", "Host");

  let input!: HTMLInputElement;
  let timer = 0;
  const type = (v: string) => {
    setText(v);
    clearTimeout(timer);
    timer = window.setTimeout(() => setParams({ q: v.trim(), open: "" }), 180);
  };
  createEffect(on(() => param("q"), (q) => q !== text().trim() && setText(q), { defer: true }));

  // The change a link points at may be older than the ones listed: by time it goes last, not first.
  const list = createMemo(() => {
    const cs = [...(data.v?.Changes ?? [])];
    return param("sort") ? cs : cs.sort((a, b) => Date.parse(b.End) - Date.parse(a.End));
  });
  const opened = createMemo(() => list().find((c) => holds(c, param("open"))));
  createEffect(() => {
    if (param("open") && data.v && !data.busy() && !opened() && new URLSearchParams(asked().split("?")[1]).get("open") !== param("open")) setAsked(url());
  });
  const show = (id: number) => setParams({ open: String(id) }, param("open") ? "replace" : "push");
  const open = (c: Change | undefined) => {
    if (!c) return;
    show(c.Pipelines.at(-1)!.ID);
    queueMicrotask(() => document.getElementById(c.Key)?.scrollIntoView({ block: "nearest" }));
  };
  const step = (d: 1 | -1) => {
    const at = list().findIndex((c) => holds(c, param("open")));
    open(list()[at < 0 ? 0 : at + d]);
  };
  const close = () => {
    const key = opened()?.Key ?? "";
    setParams({ open: "" });
    document.getElementById(key)?.focus({ preventScroll: true });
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
    const c = opened();
    if (c) queueMicrotask(() => document.getElementById(c.Key)?.scrollIntoView({ block: "center" }));
  });

  // One scale for the whole list, so a long bar is a long pipeline.
  const top = createMemo(() => Math.max(60, ...list().map((c) => c.ActiveS)));
  const days = createMemo(() => {
    if (param("sort")) return [{ day: "", of: list() }];
    const out: { day: string; of: Change[] }[] = [];
    for (const c of list()) {
      const day = dayName(c.End);
      if (out.at(-1)?.day !== day) out.push({ day, of: [] });
      out.at(-1)!.of.push(c);
    }
    return out;
  });

  return (
    <Page title="Pipelines" wide data={data} controls={<Show when={data.v}>{(v) => <Lag of={v().Fresh} />}</Show>}>
      <Show when={data.v!.Total} fallback={<p class="empty">No pipeline yet. They appear once a host with a gitlab-runner journal has been scanned.</p>}>
        <LiveDeck of={servers.v?.Servers ?? []} to={servers.v?.To ?? ""} tick={servers.since()} />
        <Show when={data.v!.GitLab.Error}><p class="note">Titles, branches and results may be out of date: {data.v!.GitLab.Error}.</p></Show>
        <div class="split">
          <div class="list-side">
            <form class="tools" onSubmit={(e) => (e.preventDefault(), setParams({ q: text().trim(), open: "" }))}>
              <Choice label="Order" value={param("sort") as ""} of={SORTS} set={(v) => setParams({ sort: v })} />
              <Show when={param("hour")}>
                <button type="button" class="chip" onClick={() => setParams({ hour: "" })}>{hourName(Number(param("hour")) * 1000)}<Icon name="close" /><span class="vh">show every hour</span></button>
              </Show>
              <label class="find">
                <Icon name="search" /><span class="vh">Project, title, branch, merge request, pipeline or job</span>
                <input ref={input} type="search" value={text()} onInput={(e) => type(e.currentTarget.value)} placeholder={data.v!.GitLab.On ? "Title, branch, project or !12" : "Project, pipeline or job"} list="projects" spellcheck={false} autocomplete="off" />
                <Show when={!text()}><kbd aria-hidden="true">/</kbd></Show>
              </label>
              <datalist id="projects"><For each={data.v!.Projects}>{(p) => <option value={p.Name} />}</For></datalist>
            </form>
            <Show when={list().length} fallback={<p class="empty">No pipeline matches. <button type="button" class="text" onClick={() => setParams({ q: "", hour: "" })}>Show all</button></p>}>
              <div class="changes" data-old={data.busy() || undefined}>
                <For each={days()}>
                  {(d) => (
                    <section class="day">
                      <Show when={d.day}><h2>{d.day}<span>{dur(d.of.reduce((a, c) => a + c.WaitS, 0))} waiting</span></h2></Show>
                      <For each={d.of}>{(c) => <Row c={c} top={top()} open={param("open")} pick={() => (holds(c, param("open")) ? close() : open(c))} />}</For>
                    </section>
                  )}
                </For>
              </div>
              <Show when={data.v!.Matching > list().length}>
                <p class="empty">The first {list().length} of {num(data.v!.Matching)}. Search, or pick an hour of the week, to see others.</p>
              </Show>
            </Show>
          </div>
          <div class="deck-side">
            <Show when={opened()} fallback={<Week page={data.v!} />}>
              {(c) => <Peek c={c()} p={c().Pipelines.find((p) => String(p.ID) === param("open"))!} show={show} step={step} close={close} />}
            </Show>
          </div>
        </div>
      </Show>
    </Page>
  );
}

function Row(props: { c: Change; top: number; open: string; pick: () => void }) {
  const name = () => named(props.c);
  const ax = createMemo(() => axis(props.c.Segs ?? []));
  const lines = () => props.c.Pipelines.slice(-LINES);
  const extra = () => (props.c.Twice ?? []).reduce((a, t) => a + t.S, 0);
  return (
    <button type="button" class="change" id={props.c.Key} aria-expanded={holds(props.c, props.open)} onClick={props.pick} title={props.c.Why}>
      <State of={props.c.Status} />
      <span class="change-name"><b>{name().title}</b><small><For each={name().where}>{(w) => <span>{w}</span>}</For></small></span>
      <span class="change-n" data-worth={props.c.WaitS >= WORTH || undefined}><Show when={props.c.WaitKnown} fallback={<b>-</b>}><b>{props.c.WaitS >= 1 ? dur(props.c.WaitS) : "0s"}</b></Show><small>waited</small></span>
      <span class="change-n"><b>{dur(props.c.ActiveS)}</b><small>{props.c.Running ? "so far" : "in all"}</small></span>
      <span class="change-age">{props.c.Running ? "now" : ago((Date.now() - Date.parse(props.c.End)) / 1000)}</span>
      <span class="reels" data-one={lines().length === 1 || undefined}>
        <For each={lines()}>
          {(p) => (
            <span class="reel-line" data-on={(lines().length > 1 && String(p.ID) === props.open) || undefined}>
              <Show when={lines().length > 1}><span class="reel-id">#{p.ID}</span></Show>
              <span class="reel-bar"><span style={{ width: `${Math.max(1, (100 * props.c.ActiveS) / props.top)}%` }}>
                <For each={track(p, props.c, ax().x)}>{(g) => <i class={g.kind === "wait" ? "w" : "r"} data-is={g.kind === "run" ? p.Status : undefined} style={{ left: `${g.x}%`, width: `${g.w}%` }} />}</For>
              </span></span>
              <Show when={lines().length > 1}><span class="reel-say">{[started(p, props.c), p.Status === "passed" || p.Status === "warned" ? "" : p.Status].filter(Boolean).join(", ")}</span></Show>
            </span>
          )}
        </For>
      </span>
      <Show when={props.c.Pipelines.length > LINES}><span class="change-note">and {props.c.Pipelines.length - LINES} earlier pipelines</span></Show>
      <Show when={extra() >= WORTH}><span class="change-note hot">The same commit ran twice at once: {dur(extra())} of slot time went into copies.</span></Show>
    </button>
  );
}

const jobName = (j: Job) => j.Name || `Job #${j.ID}`;

/** The verdict on a pipeline, for someone who has five seconds. */
function verdict(p: Pipeline): [string, string] {
  const long = (p.Jobs ?? []).reduce((a, j) => (j.RunS > a.RunS ? j : a), p.Jobs![0]!);
  const pct = Math.round((100 * p.WaitS) / (p.ActiveS || 1));
  const cut = (p.Jobs ?? []).find((j) => j.FailureReason.includes("timeout"));
  if (!p.Jobs?.length) return ["No job seen", ""];
  if (p.Running) return [`Running, ${dur(p.ActiveS)} so far`, p.WaitS >= WORTH ? `${dur(p.WaitS)} of that in line for ${p.WaitedFor}.` : "It hardly waited."];
  if (!p.WaitKnown) return [`Ran for ${dur(p.RunS)}`, "How long its jobs queued was not recorded."];
  if (p.WaitS >= WORTH && pct >= 50) return [`${pct}% of this was waiting`, `${dur(p.WaitS)} in line for ${p.WaitedFor}, then ${dur(p.RunS)} of work.`];
  if (cut) return [`A job timed out after ${dur(cut.RunS)}`, `${jobName(cut)} on ${cut.Runner} was stopped at its limit.${p.WaitS >= WORTH ? ` The pipeline also waited ${dur(p.WaitS)}.` : ""}`];
  const wait = p.WaitS >= WORTH ? ` It also waited ${dur(p.WaitS)} for ${p.WaitedFor}.` : " It hardly waited.";
  if ((p.Jobs?.length ?? 0) > 1 && long.RunS >= 0.6 * p.ActiveS) return [long.Name ? `${long.Name} took ${dur(long.RunS)}` : `One job took ${dur(long.RunS)}`, `${jobName(long)} ran for most of the ${dur(p.ActiveS)}.${wait}`];
  return [`Ran for ${dur(p.RunS)}`, `${plural(p.Jobs?.length ?? 0, "job")}.${wait}`];
}

function Peek(props: { c: Change; p: Pipeline; show: (id: number) => void; step: (d: 1 | -1) => void; close: () => void }) {
  const ax = createMemo(() => axis(props.p.Segs ?? []));
  const say = () => verdict(props.p);
  const more = live<PipelineDetail>(() => `/api/v1/ui/pipelines/${props.p.ID}`);
  const detail = () => (more.v?.ID === props.p.ID ? more.v : undefined);
  const ran = (id: number) => detail()?.Ran.find((r) => r.JobID === id);
  /** Its longest job, when the server had too little CPU for it: then a free runner would not have helped. */
  const starved = () => {
    const long = (props.p.Jobs ?? []).reduce((a, j) => (j.RunS > a.RunS ? j : a), props.p.Jobs![0]!);
    const r = ran(long.ID);
    return r && r.PCPU >= SHORT && props.p.RunS > props.p.WaitS ? { ...r, host: long.Host, name: jobName(long) } : undefined;
  };
  const copy = () => (props.c.Twice ?? []).find((t) => t.Pipelines.includes(props.p.ID));
  return (
    <aside class="screen peek" aria-label={`Pipeline ${props.p.ID}`}>
      <header>
        <State of={props.p.Status} />
        <div class="peek-name"><b>{named(props.c).title}</b><small>{split(props.p.Project)[0]} <Show when={props.c.MR}>{(m) => <Show when={m().Link} fallback={<>!{m().IID}</>}><a href={m().Link} target="_blank" rel="noreferrer">!{m().IID}</a></Show>}</Show> #{props.p.ID}</small></div>
        <button type="button" class="icon" onClick={() => props.step(-1)} title="Previous (K)"><Icon name="up" /><span class="vh">Previous change</span></button>
        <button type="button" class="icon" onClick={() => props.step(1)} title="Next (J)"><Icon name="down" /><span class="vh">Next change</span></button>
        <button type="button" class="icon" onClick={props.close} title="Close (Esc)"><Icon name="close" /><span class="vh">Close</span></button>
      </header>
      <Show when={props.c.Pipelines.length > 1}>
        <div class="takes" role="group" aria-label="Pipelines of this change">
          <For each={props.c.Pipelines}>
            {(p) => <button type="button" aria-pressed={p.ID === props.p.ID} onClick={() => props.show(p.ID)}><i data-is={p.Status} /><b>#{p.ID}</b><small>{started(p, props.c) || time(p.Start)}</small></button>}
          </For>
        </div>
      </Show>
      <div class="peek-in">
        <div class="verdict">
          <h2>{say()[0]}</h2>
          <p>{say()[1]}</p>
          <Show when={props.p.Status === "canceled"}><p>It was canceled.</p></Show>
          <Show when={copy()}>{(t) => <p class="hot">{t().Pipelines.map((id) => `#${id}`).join(" and ")} ran the same commit at the same time. Both ran {t().Jobs.join(", ")}: {dur(t().S)} of slot time went into copies.</p>}</Show>
          <Show when={starved()}>{(r) => <p>{r().host} was short of CPU: while {r().name} ran, work stood in line for a core {pct(r().PCPU)} of the time.</p>}</Show>
        </div>
        <dl class="sum">
          <div data-hot={props.p.WaitS >= WORTH || undefined}><dd>{props.p.WaitKnown ? dur(props.p.WaitS) : "-"}</dd><dt><i class="w" />waiting</dt></div>
          <div><dd>{dur(props.p.RunS)}</dd><dt><i class="r" />running</dt></div>
          <Show when={props.p.IdleS >= 1}><div title="A manual step, a retry, or a job on a runner Silo does not see"><dd>{dur(props.p.IdleS)}</dd><dt><i class="z" />nothing to run</dt></div></Show>
        </dl>
        <h3>Jobs</h3>
        <div class="lanes">
          <div class="lane-axis" aria-hidden="true"><For each={ax().ticks}>{(t) => <i style={{ left: `${t.x}%` }}><span>{t.label ? dur(t.label) : "0"}</span></i>}</For></div>
          <ol><For each={props.p.Jobs}>{(j) => <Lane j={j} x={ax().x} gaps={ax().gaps} ran={ran(j.ID)} />}</For></ol>
        </div>
        <Show when={detail()?.Waits.length}><WhyWaited of={detail()!.Waits} name={(id) => props.p.Jobs?.find((j) => j.ID === id)?.Name ?? ""} /></Show>
        <Show when={detail()}>{(d) => <Meanwhile d={d()} p={props.p} x={ax().x} />}</Show>
        <dl class="props">
          <div><dt>Project</dt><dd><button type="button" class="text" onClick={() => setParams({ q: props.p.Project, open: "" })}>{props.p.Project}</button></dd></div>
          <Show when={props.p.SHA}><div><dt>Commit</dt><dd>{props.p.SHA.slice(0, 9)}<Show when={props.p.Branch}> on {props.p.Branch}</Show></dd></div></Show>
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
        <Show when={props.j.Link} fallback={<b>{props.j.Name || `#${props.j.ID}`}</b>}><a href={props.j.Link} target="_blank" rel="noreferrer">{props.j.Name || `#${props.j.ID}`}</a></Show>
        <span title={props.j.Name ? `Job #${props.j.ID}` : undefined}>{props.j.Runner}</span>
        <Show when={props.j.Failed}><em>{props.j.FailureReason || "failed"}{props.j.Allowed ? ", allowed to" : ""}</em></Show>
        <Show when={props.j.Canceled}><span>canceled</span></Show>
        <Show when={(props.ran?.PCPU ?? 0) >= SHORT}><span class="hot" title={`While it ran, work on ${props.j.Host} stood in line for a core ${pct(props.ran!.PCPU)} of the time`}>short of CPU</span></Show>
        <span class="lane-n">
          <Show when={props.j.WaitKnown && props.j.WaitS >= 1}><span data-worth={props.j.WaitS >= WORTH || undefined}>{dur(props.j.WaitS)}<Show when={props.j.QueueSize > 1}> behind {num(props.j.QueueSize - 1)}</Show></span></Show>
          <b>{dur(props.j.RunS)}</b>
        </span>
      </div>
      <div class="lane" role="img" aria-label={`${props.j.WaitKnown ? `waited ${dur(props.j.WaitS)}, ` : ""}ran ${dur(props.j.RunS)}${props.j.Failed ? ", failed" : props.j.Canceled ? ", canceled" : ""}`}>
        <For each={props.gaps}>{(g) => <u style={{ left: `${g.x}%`, width: `${g.w}%` }} title={`${dur(g.s)} with nothing to run`} />}</For>
        <Show when={props.j.WaitS > 0}><i class="w" style={{ left: `${q()}%`, width: `${s() - q()}%` }} /></Show>
        <i class="r" data-failed={props.j.Failed || undefined} data-canceled={props.j.Canceled || undefined} data-live={props.j.Running || undefined} style={{ left: `${s()}%`, width: `${e() - s()}%` }} />
      </div>
    </li>
  );
}
