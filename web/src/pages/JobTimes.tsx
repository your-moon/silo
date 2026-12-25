import { createSignal, For, Show } from "solid-js";
import { live } from "../api";
import { dur, num, plural } from "../format";
import { trend } from "../insights";
import type { JobName, JobTimesPage, RunnerLine } from "../types";
import { Badge, Name, Page, Section, Table } from "../ui";

export default function JobTimes() {
  const data = live<JobTimesPage>(() => "/api/v1/ui/jobs");
  const v = () => data.v!;
  const [open, setOpen] = createSignal<ReadonlySet<string>>(new Set()); // by project, so a new order keeps what is open
  const toggle = (project: string) => setOpen((old) => {
    const now = new Set(old);
    if (!now.delete(project)) now.add(project);
    return now;
  });
  return (
    <Page title="Job times" data={data}>
      <Show when={v().Any} fallback={<p class="empty">No finished job on record yet. Jobs appear once a host with a gitlab-runner journal has been scanned.</p>}>
        <Show when={v().Slowed?.length}>
          <Section id="slowed" title="Slowed down recently" lede="Half as long again as before, or worse, by the typical run that passed.">
            <ul class="list"><For each={v().Slowed}>{(s) => <li><Badge tone="warning">{s.By.toFixed(1)}x</Badge><span><b>{s.Job}</b> in <Name href={s.Link}>{s.Project}</Name>: {s.Note}</span></li>}</For></ul>
            <Show when={v().SlowedMore}><p>{plural(v().SlowedMore, "more job")} not shown.</p></Show>
          </Section>
        </Show>
        <Show when={v().Slow?.length}>
          <Section id="slow" title="Slower than the rest of its pool">
            <ul class="list"><For each={v().Slow}>{(s) => <li><span><b><Name href={s.Link}>{s.Project}</Name></b> {s.Note}</span></li>}</For></ul>
          </Section>
        </Show>
        <Show when={v().Projects?.length}>
          <Section id="times" title="How long jobs run"
            lede="Jobs that passed, over the last 7 days. The mark is the typical time, the bar runs to what the slowest tenth took.">
            <Table heads={["Project", "Runner", "Jobs>", "Failed>", "Typical>", "Slowest tenth>", ""]}>
              <For each={v().Projects}>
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
                        <Show when={p.JobNames?.length}>
                          <button type="button" class="text" aria-expanded={open().has(p.Project)} onClick={() => toggle(p.Project)}>
                            {open().has(p.Project) ? "Hide jobs" : plural(p.JobNames!.length + p.NamesMore, "job")} by name<span class="vh"> of {p.Project}</span>
                          </button>
                          <Show when={open().has(p.Project)}><ByName of={p.JobNames!} more={p.NamesMore} project={p.Project} /></Show>
                        </Show>
                      </td>
                    </tr>
                  </tbody>
                )}
              </For>
            </Table>
            <Show when={v().ProjMore}><p>{v().ProjMore} not shown.</p></Show>
          </Section>
        </Show>
        <Show when={v().Skipped?.length}>
          <Section id="skipped" title="Skipped steps" lede={<>Steps run through <code>silo memo</code> and skipped, because the project had already passed them on exactly the same inputs. A miss found nothing, so the step ran.</>}>
            <Table heads={["Project", "Hits>", "Misses>", "Minutes saved>", "Last hit>"]}>
              <tbody><For each={v().Skipped}>{(s) => <tr><td class="main">{s.Project}</td><td class="n">{num(s.Hits)}</td><td class="n">{num(s.Misses)}</td><td class="n main">{s.Minutes}</td><td class="n q">{s.Last}</td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
        <Show when={v().HostLines?.length}>
          <Section id="hosts" title="Hosts" lede="Jobs beside evictions: a cache cleared here is a cold build there.">
            <Table heads={["Host", "Jobs, 7 d>", "Evictions, 7 d>", "Of shared caches>", ""]}>
              <tbody><For each={v().HostLines}>{(h) => <tr><td class="main"><a href={`/hosts/${encodeURIComponent(h.Host)}`}>{h.Host}</a></td><td class="n">{h.Jobs}</td><td class="n">{h.Evictions}</td><td class="n">{h.Shared}</td><td class={h.Bad ? "warn" : "q"}>{h.Note}</td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
        <Show when={v().Runners?.length}>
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
