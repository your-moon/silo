import { createEffect, createMemo, createSignal, For, on, onCleanup, onMount, type Setter, Show } from "solid-js";
import { live } from "../api";
import { dur, num, plural } from "../format";
import { trend } from "../insights";
import { type Found, has, pickJobs } from "../jobs";
import { param, setParams } from "../router";
import type { JobName, JobTimesPage, RunnerLine } from "../types";
import { Badge, Icon, Name, Page, Section, Table } from "../ui";

export default function JobTimes() {
  const data = live<JobTimesPage>(() => "/api/v1/ui/jobs");
  const v = () => data.v!;
  const [open, setOpen] = createSignal<ReadonlySet<string>>(new Set()); // by project, so a new order keeps what is open
  const [shut, setShut] = createSignal<ReadonlySet<string>>(new Set()); // of those a filter opened

  const [text, setText] = createSignal(param("q")); // filters at once; the address follows
  const issues = () => param("only") === "issues";
  const filtered = () => !!text().trim() || issues();
  const found = createMemo(() => pickJobs(data.v?.Projects ?? [], text(), issues()));
  const of = (p: Project) => found().get(p.Project) ?? NONE;
  const projects = createMemo(() => (data.v?.Projects ?? []).filter((p) => found().has(p.Project)));
  const slowed = createMemo(() => (data.v?.Slowed ?? []).filter((s) => has(`${s.Project} ${s.Job}`, text())));
  const slow = createMemo(() => (issues() ? [] : (data.v?.Slow ?? []).filter((s) => has(s.Project, text()))));
  const skipped = createMemo(() => (issues() ? [] : (data.v?.Skipped ?? []).filter((s) => has(s.Project, text()))));
  const named = () => !!data.v?.Projects?.some((p) => p.JobNames?.length);
  /** What the server left out of its answer, and so no filter here can find. */
  const unseen = () => {
    const jobs = (data.v?.Projects ?? []).reduce((n, p) => n + p.NamesMore, 0);
    return [data.v?.ProjMore, jobs && plural(jobs, "faster job")].filter(Boolean).join(" and ");
  };
  const isOpen = (p: Project) => (of(p).open ? !shut().has(p.Project) : open().has(p.Project));
  const toggle = (p: Project) => flip(of(p).open ? setShut : setOpen, p.Project);
  createEffect(on([text, issues], () => setShut(new Set<string>()), { defer: true }));

  let input: HTMLInputElement | undefined;
  let timer = 0;
  const type = (v: string) => {
    setText(v);
    clearTimeout(timer);
    timer = window.setTimeout(() => setParams({ q: v.trim() }), 180);
  };
  const all = () => (clearTimeout(timer), setText(""), setParams({ q: "", only: "" }));
  createEffect(on(() => param("q"), (q) => q !== text().trim() && setText(q), { defer: true }));
  const keys = (e: KeyboardEvent) => {
    if (e.key !== "/" || e.metaKey || e.ctrlKey || e.altKey || !input || (e.target as Element).closest("input,select,textarea")) return;
    e.preventDefault();
    input.focus();
    input.select();
  };
  onMount(() => addEventListener("keydown", keys));
  onCleanup(() => (removeEventListener("keydown", keys), clearTimeout(timer)));

  return (
    <Page title="Job times" data={data} controls={
      <Show when={data.v?.Any}>
        <form onSubmit={(e) => e.preventDefault()}>
          <label class="find">
            <Icon name="search" /><span class="vh">Project or job</span>
            <input ref={input} type="search" value={text()} onInput={(e) => type(e.currentTarget.value)} placeholder="Find a project or job" spellcheck={false} autocomplete="off" />
            <Show when={!text()}><kbd aria-hidden="true">/</kbd></Show>
          </label>
          <Show when={named() || issues()}>
            <button type="button" class="flip" aria-pressed={issues()} title="Slower in the last 48 hours, or failed on a commit it passed on too" onClick={() => setParams({ only: issues() ? "" : "issues" })}>Only slowed or flaky</button>
          </Show>
        </form>
      </Show>
    }>
      <Show when={v().Any} fallback={<p class="empty">No finished job on record yet. Jobs appear once a host with a gitlab-runner journal has been scanned.</p>}>
        <Show when={filtered() && !projects().length && !slowed().length && !slow().length && !skipped().length}>
          <p class="empty">{text().trim() ? "No project or job matches." : "No job slowed down or was flaky in the last 7 days."} <button type="button" class="text" onClick={all}>Show all</button></p>
        </Show>
        <Show when={slowed().length}>
          <Section id="slowed" title="Slowed down recently" lede="Half as long again as before, or worse, by the typical run that passed.">
            <ul class="list"><For each={slowed()}>{(s) => <li><Badge tone="warning">{s.By.toFixed(1)}x</Badge><span><b>{s.Job}</b> in <Name href={s.Link}>{s.Project}</Name>: {s.Note}</span></li>}</For></ul>
            <Show when={v().SlowedMore}><p>{plural(v().SlowedMore, "more job")} not shown.</p></Show>
          </Section>
        </Show>
        <Show when={slow().length}>
          <Section id="slow" title="Slower than the rest of its pool">
            <ul class="list"><For each={slow()}>{(s) => <li><span><b><Name href={s.Link}>{s.Project}</Name></b> {s.Note}</span></li>}</For></ul>
          </Section>
        </Show>
        <Show when={projects().length}>
          <Section id="times" title="How long jobs run"
            lede="Jobs that passed, over the last 7 days. The mark is the typical time, the bar runs to what the slowest tenth took.">
            <Table heads={["Project", "Runner", "Jobs>", "Failed>", "Typical>", "Slowest tenth>", ""]}>
              <For each={projects()}>
                {(p) => (
                  <tbody>
                    <Show when={only(p)} fallback={<>
                      <tr class="group">
                        <td colspan="2" class="main"><Name href={p.Link}>{p.Project}</Name></td>
                        <td class="n main">{num(p.Jobs)}</td><td class="n main" classList={{ warn: p.Failed > 0 }}>{num(p.Failed)}</td><td colspan="3" />
                      </tr>
                      <For each={p.Pools}>
                        {(pool) => (
                          <For each={pool.Lines}>
                            {(l, i) => (
                              <tr class="runner" data-slow={l.Slow || undefined}>
                                <td>{l.Runner}<Show when={i() === 0}><small>{pool.Heading}</small></Show></td><td class="q nw">{l.Host}</td>
                                <Times l={l} />
                              </tr>
                            )}
                          </For>
                        )}
                      </For>
                    </>}>
                      {(l) => (
                        <tr class="group">
                          <td class="main"><Name href={p.Link}>{p.Project}</Name></td><td class="q nw">{l().Runner}</td>
                          <Times l={l()} />
                        </tr>
                      )}
                    </Show>
                    <tr class="end">
                      <td colspan="7">
                        <For each={p.Evicted}>{(e) => <small>{e}</small>}</For>
                        <Show when={of(p).jobs.length}>
                          <button type="button" class="text" aria-expanded={isOpen(p)} onClick={() => toggle(p)}>
                            {isOpen(p) ? "Hide jobs" : count(p, of(p).jobs.length)} by name<span class="vh"> of {p.Project}</span>
                          </button>
                          <Show when={isOpen(p)}><ByName of={of(p).jobs} more={p.NamesMore} project={p.Project} /></Show>
                        </Show>
                      </td>
                    </tr>
                  </tbody>
                )}
              </For>
            </Table>
            <Show when={!filtered() && v().ProjMore}><p>{v().ProjMore} not shown.</p></Show>
          </Section>
        </Show>
        <Show when={filtered() && unseen()}><p class="empty">This page does not have them all: {unseen()} could not be searched.</p></Show>
        <Show when={skipped().length}>
          <Section id="skipped" title="Skipped steps" lede={<>Steps run through <code>silo memo</code> and skipped, because the project had already passed them on exactly the same inputs. A miss found nothing, so the step ran.</>}>
            <Table heads={["Project", "Hits>", "Misses>", "Minutes saved>", "Last hit>"]}>
              <tbody><For each={skipped()}>{(s) => <tr><td class="main">{s.Project}</td><td class="n">{num(s.Hits)}</td><td class="n">{num(s.Misses)}</td><td class="n main">{s.Minutes}</td><td class="n q">{s.Last}</td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
        <Show when={!filtered() && v().HostLines?.length}>
          <Section id="hosts" title="Hosts" lede="Jobs beside evictions: a cache cleared here is a cold build there.">
            <Table heads={["Host", "Jobs, 7 d>", "Evictions, 7 d>", "Of shared caches>", ""]}>
              <tbody><For each={v().HostLines}>{(h) => <tr><td class="main"><a href={`/hosts/${encodeURIComponent(h.Host)}`}>{h.Host}</a></td><td class="n">{h.Jobs}</td><td class="n">{h.Evictions}</td><td class="n">{h.Shared}</td><td class={h.Bad ? "warn" : "q"}>{h.Note}</td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
        <Show when={!filtered() && v().Runners?.length}>
          <Section id="runners" title="Runner tokens">
            <Table heads={["Runner", "Name", "Host", "Jobs, 7 d>", "Last job>"]}>
              <tbody><For each={v().Runners}>{(r) => <tr><td class="main">{r.Runner}</td><td>{r.Name}</td><td class="q nw">{r.Host}</td><td class="n">{r.Jobs}</td><td class="n q">{r.Last}</td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
      </Show>
    </Page>
  );
}

type Project = NonNullable<JobTimesPage["Projects"]>[number];
const NONE: Found = { jobs: [], open: false };

const flip = (set: Setter<ReadonlySet<string>>, project: string) => set((old) => {
  const now = new Set(old);
  if (!now.delete(project)) now.add(project);
  return now;
});

/** "12 jobs", "3 of 12 jobs" when a filter leaves some out. */
const count = (p: Project, shown: number) => {
  const listed = p.JobNames?.length ?? 0;
  return (shown < listed ? `${num(shown)} of ` : "") + plural(listed + p.NamesMore, "job");
};

/** The one runner a project used: it needs no rows of its own. */
const only = (p: Project): RunnerLine | undefined => {
  const lines = (p.Pools ?? []).flatMap((x) => x.Lines ?? []);
  return lines.length === 1 ? lines[0] : undefined;
};

/** The jobs of one project by the names in its .gitlab-ci.yml. */
const ByName = (props: { of: JobName[]; more: number; project: string }) => (
  <div class="by-name">
    <Table label={`Jobs of ${props.project} by name`} heads={["Job", "Runs>", "Failed>", "Flaky>", "Typical>", "Slowest tenth>", "Trend>"]}>
      <tbody>
        <For each={props.of}>
          {(j) => (
            <tr>
              <td class="main long">{j.Name}</td>
              <td class="n q">{num(j.Jobs)}</td><td class={`n ${j.Failed ? "warn" : "q"}`}>{num(j.Failed)}</td>
              <td class={`n ${j.Flakes ? "warn" : "q"}`} title={j.Flakes ? "Failures on a commit the same job passed on too" : undefined}>{num(j.Flakes)}</td>
              <td class="n">{j.HasDur ? dur(j.P50S) : "-"}</td><td class="n q">{j.HasDur ? dur(j.P90S) : "-"}</td>
              <td class="n" title="The last 48 hours against the days before"><Show when={j.Regression} fallback={<span class="mut">{trend(j)}</span>}><Badge tone="warning">{trend(j)}</Badge></Show></td>
            </tr>
          )}
        </For>
      </tbody>
    </Table>
    <Show when={props.more}><p class="mut">{plural(props.more, "faster job")} not shown.</p></Show>
  </div>
);

const Times = (props: { l: RunnerLine }) => (
  <>
    <td class="n q">{num(props.l.Jobs)}</td><td class={`n ${props.l.Failed ? "warn" : "q"}`}>{num(props.l.Failed)}</td>
    <td class="n">{props.l.HasDur ? dur(props.l.P50S) : "-"}</td><td class="n q">{props.l.HasDur ? dur(props.l.P90S) : "-"}</td>
    <td style={{ width: "26%" }}><Show when={props.l.HasDur}><span class="range" aria-hidden="true"><i style={{ left: `${props.l.Left}%`, width: `${props.l.Width}%` }} /><b style={{ left: `${props.l.Left}%` }} /></span></Show></td>
  </>
);
