import { createEffect, createMemo, createSignal, For, on, onCleanup, onMount, Show } from "solid-js";
import { live } from "../api";
import { ago, dur, num, plural, when } from "../format";
import { param, setParams } from "../router";
import { axis } from "../timeline";
import type { Job, Pipeline, PipelinesPage } from "../types";
import { Choice, Lag, Page } from "../ui";

const SORTS = [["", "Newest"], ["slowest", "Slowest"], ["waited", "Longest wait"]] as const;

export default function Pipelines() {
  const [text, setText] = createSignal(param("q"));
  const url = () => {
    const q = new URLSearchParams();
    for (const k of ["q", "sort", "open"]) if (param(k)) q.set(k, param(k));
    return `/api/v1/ui/pipelines${q.size ? `?${q}` : ""}`;
  };
  // `open` only matters to the server on arrival; opening rows must not ask again.
  const [first, setFirst] = createSignal(url());
  createEffect(on([() => param("q"), () => param("sort")], () => setFirst(url()), { defer: true }));
  const data = live<PipelinesPage>(first);

  let input!: HTMLInputElement;
  let list!: HTMLUListElement;
  let timer = 0;
  const type = (v: string) => {
    setText(v);
    clearTimeout(timer);
    timer = window.setTimeout(() => setParams({ q: v.trim(), open: "" }), 180);
  };
  createEffect(on(() => param("q"), (q) => q !== text().trim() && setText(q), { defer: true }));
  const keys = (e: KeyboardEvent) => {
    if (e.key === "/" && !(e.target as Element).closest("input,select,textarea") && !e.metaKey && !e.ctrlKey) {
      e.preventDefault();
      input.focus();
      input.select();
    }
  };
  onMount(() => addEventListener("keydown", keys));
  onCleanup(() => (removeEventListener("keydown", keys), clearTimeout(timer)));
  const step = (e: KeyboardEvent) => {
    const d = e.key === "ArrowDown" ? 1 : e.key === "ArrowUp" ? -1 : 0;
    const rows = [...list.querySelectorAll<HTMLElement>(".pipe-row")];
    const at = rows.indexOf(document.activeElement as HTMLElement);
    if (!d || at < 0) return;
    e.preventDefault();
    rows[at + d]?.focus();
  };

  // A shared link opens its pipeline and brings it into view, once.
  let shown = false;
  createEffect(() => {
    if (!data.v || shown) return;
    shown = true;
    if (param("open")) queueMicrotask(() => document.getElementById(`p${param("open")}`)?.scrollIntoView({ block: "start" }));
  });

  return (
    <Page
      title="Pipelines"
      data={data}
      sub={<>Why each one took as long as it did, over the last 7 days. <Show when={data.v}>{(v) => <Lag of={v().Fresh} />}</Show></>}
      controls={
        <form onSubmit={(e) => (e.preventDefault(), setParams({ q: text().trim(), open: "" }))}>
          <label class="vh" for="q">Project, pipeline or job id</label>
          <span class="search">
            <input ref={input} id="q" type="search" value={text()} onInput={(e) => type(e.currentTarget.value)} placeholder="Project, pipeline or job id" list="projects" spellcheck={false} autocomplete="off" />
            <Show when={!text()}><kbd aria-hidden="true">/</kbd></Show>
          </span>
          <datalist id="projects"><For each={data.v?.Projects}>{(p) => <option value={p.Name} />}</For></datalist>
          <Choice label="Order" value={param("sort") as ""} of={SORTS} set={(v) => setParams({ sort: v })} />
        </form>
      }
    >
      <Show when={data.v!.Total} fallback={<Empty />}>
        <Show when={!data.v!.AnyWait}>
          <p class="note">Queue times are not recorded yet, so only running time is shown. They start after silo is updated on the runner hosts.</p>
        </Show>
        <div class="pipes-wrap"><div class="key" aria-hidden="true"><span class="k-wait">waiting for a runner</span><span class="k-run">running</span><span class="k-fail">failed</span></div>
        <Show when={data.v!.Pipelines.length} fallback={<p class="empty">Nothing matches “{param("q")}” in the last 7 days.</p>}>
          <ul class="pipes" ref={list} onKeyDown={step} data-old={data.busy() || undefined}>
            <For each={data.v!.Pipelines}>{(p) => <Row p={p} />}</For>
          </ul>
          <Show when={data.v!.Matching > data.v!.Pipelines.length}>
            <p class="mut">The first {data.v!.Pipelines.length} of {num(data.v!.Matching)}. Search for a project to see the rest of its pipelines.</p>
          </Show>
        </Show></div>
      </Show>
    </Page>
  );
}

const Empty = () => <p class="empty">No pipeline yet. They appear once a host with a gitlab-runner journal has been scanned.</p>;

function Row(props: { p: Pipeline }) {
  const id = () => String(props.p.ID);
  const open = () => param("open") === id();
  const share = (kind: "wait" | "run") => (100 * (kind === "wait" ? props.p.WaitS : props.p.RunS)) / (props.p.ActiveS || 1);
  return (
    <li id={`p${id()}`} data-open={open() || undefined}>
      <button type="button" class="pipe-row" aria-expanded={open()} aria-controls={`d${id()}`} onClick={() => setParams({ open: open() ? "" : id() }, open() ? "replace" : "push")}>
        <i class="dot" data-tone={props.p.Failed ? "danger" : "ok"} />
        <span class="vh">{props.p.Failed ? "failed" : "passed"}</span>
        <span class="pipe-what"><b>{props.p.Project}</b><span class="mut">#{id()}</span></span>
        <span class="pipe-why">{props.p.Why}</span>
        <span class="split" data-failed={props.p.Failed || undefined}><i class="w" style={{ width: `${share("wait")}%` }} /><i class="r" style={{ width: `${share("run")}%` }} /></span>
        <span class="n pipe-dur">{dur(props.p.ActiveS)}</span>
        <span class="n mut pipe-age">{ago((Date.now() - Date.parse(props.p.End)) / 1000)} ago</span>
      </button>
      <Show when={open()}><Waterfall p={props.p} /></Show>
    </li>
  );
}

function Waterfall(props: { p: Pipeline }) {
  const ax = createMemo(() => axis(props.p.Segs ?? []));
  const jobs = () => props.p.Jobs ?? [];
  return (
    <div class="fall" id={`d${props.p.ID}`}>
      <dl class="figs">
        <div><dt>Waiting only</dt><dd>{props.p.WaitKnown ? dur(props.p.WaitS) : "not recorded"}</dd><dd>{props.p.WaitS >= 1 ? `mostly for ${props.p.WaitedFor}` : "no job held it up"}</dd></div>
        <div><dt>Running</dt><dd>{dur(props.p.RunS)}</dd><dd>{plural(jobs().length, "job")}</dd></div>
        <Show when={props.p.IdleS >= 1}><div><dt>Nothing to run</dt><dd>{dur(props.p.IdleS)}</dd><dd>a manual step, a retry, or a runner outside Silo</dd></div></Show>
        <div><dt>Started</dt><dd>{when(props.p.Start)}</dd><dd><Show when={props.p.Link}><a class="out" href={props.p.Link} target="_blank" rel="noreferrer">Open in GitLab</a></Show></dd></div>
      </dl>
      <div class="table">
        <table class="falls" aria-label={`Jobs of pipeline ${props.p.ID}`}>
          <thead>
            <tr>
              <th>Job</th><th>Runner</th>
              <th class="lane-h"><span class="ticks" aria-hidden="true"><For each={ax().ticks}>{(t) => <i style={{ left: `${t.x}%` }}>{t.label ? dur(t.label) : "0"}</i>}</For></span><span class="vh">Timeline</span></th>
              <th class="n">Waited</th><th class="n">Ran</th>
            </tr>
          </thead>
          <tbody><For each={jobs()}>{(j) => <JobRow j={j} x={ax().x} gaps={ax().gaps} />}</For></tbody>
        </table>
      </div>
    </div>
  );
}

function JobRow(props: { j: Job; x: (s: number) => number; gaps: { x: number; w: number; s: number }[] }) {
  const q = () => props.x(props.j.Q);
  const s = () => props.x(props.j.S);
  const e = () => props.x(props.j.E);
  const label = () => `${props.j.WaitKnown ? `waited ${dur(props.j.WaitS)}, ` : ""}ran ${dur(props.j.RunS)}${props.j.Failed ? ", failed" : ""}`;
  return (
    <tr>
      <td class="nw">
        <Show when={props.j.Link} fallback={`#${props.j.ID}`}><a href={props.j.Link} target="_blank" rel="noreferrer">#{props.j.ID}</a></Show>
        <Show when={props.j.Failed}><small class="warn">{props.j.FailureReason || "failed"}</small></Show>
      </td>
      <td class="nw">{props.j.Runner}<small>{props.j.Host}</small></td>
      <td class="lane-c">
        <span class="lane" role="img" aria-label={label()}>
          <For each={props.gaps}>{(g) => <u style={{ left: `${g.x}%`, width: `${g.w}%` }} title={`${dur(g.s)} with nothing to run`} />}</For>
          <Show when={props.j.WaitS > 0}><i class="w" style={{ left: `${q()}%`, width: `${s() - q()}%` }} /></Show>
          <i class="r" data-failed={props.j.Failed || undefined} style={{ left: `${s()}%`, width: `${e() - s()}%` }} />
        </span>
      </td>
      <td class="n">
        <Show when={props.j.WaitKnown} fallback={<span class="mut">-</span>}>{dur(props.j.WaitS)}</Show>
        <Show when={props.j.QueueSize > 1}><small>{num(props.j.QueueSize)} in line</small></Show>
      </td>
      <td class="n">{dur(props.j.RunS)}</td>
    </tr>
  );
}
