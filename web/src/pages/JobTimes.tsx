import { For, Show } from "solid-js";
import { live } from "../api";
import { dur, num } from "../format";
import type { JobTimesPage } from "../types";
import { Name, Page, Section, Table } from "../ui";

export default function JobTimes() {
  const data = live<JobTimesPage>(() => "/api/v1/ui/jobs");
  const v = () => data.v!;
  return (
    <Page title="Job times" data={data} sub="How long jobs run on each runner, over the last 7 days.">
      <Show when={v().Any} fallback={<p class="empty">No finished job on record yet. Jobs appear once a host with a gitlab-runner journal has been scanned.</p>}>
        <Show when={v().Slow?.length}>
          <Section id="slow" title="Slower than the rest of its pool">
            <ul class="list"><For each={v().Slow}>{(s) => <li><span><b><Name href={s.Link}>{s.Project}</Name></b> {s.Note}</span></li>}</For></ul>
          </Section>
        </Show>
        <Show when={v().Projects?.length}>
          <Section id="times" title="Per project, by runner pool"
            lede="Times are of the jobs that passed. Runners are compared only inside a pool: runners that accept the same jobs, from runner_pools in fleet.yaml. The dot is p50, the line runs to p90, and all rows share one log scale.">
            <Table heads={["Runner", "Host", "Jobs>", "Failed>", "p50>", "p90>", "p50 to p90"]}>
              <For each={v().Projects}>
                {(p) => (
                  <tbody>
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
                              <td class="n q">{num(l.Jobs)}</td><td class={`n ${l.Failed ? "warn" : "q"}`}>{num(l.Failed)}</td>
                              <td class="n">{l.HasDur ? dur(l.P50S) : "-"}</td><td class="n q">{l.HasDur ? dur(l.P90S) : "-"}</td>
                              <td style={{ width: "26%" }}><Show when={l.HasDur}><span class="range" aria-hidden="true"><i style={{ left: `${l.Left}%`, width: `${l.Width}%` }} /><b style={{ left: `${l.Left}%` }} /></span></Show></td>
                            </tr>
                          )}
                        </For>
                      )}
                    </For>
                    <tr class="end"><td colspan="7"><For each={p.Evicted}>{(e) => <small>{e}</small>}</For></td></tr>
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
