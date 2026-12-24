import { For, Show } from "solid-js";
import { live } from "../api";
import { Badge, Name, Page, Section, Table } from "../ui";
import type { CachesPage } from "../types";

export default function Caches() {
  const data = live<CachesPage>(() => "/api/v1/ui/caches");
  const v = () => data.v!;
  const any = () => [v().BuildCache, v().Warm, v().Dups, v().DBs, v().Prewarm].some((l) => l?.length);
  return (
    <Page title="Caches" data={data} sub="What the pool keeps so the next job starts warm.">
      <Show when={any()} fallback={<p class="empty">Nothing kept yet. This page fills in once hosts report project caches, or when the build cache, <code>silo db</code> or pre-warmed images are set up.</p>}>
        <Show when={v().BuildCache?.length}>
          <Section id="build-cache" title="Build cache" lede="Task outputs stored by one CI job and taken by the next, on any runner. Entries and size are on disk now; hits, misses and stores count since the server started. The oldest used go first when the disk is short.">
            <Table heads={["Protocol", "Entries>", "Size>", "Hits>", "Misses>", "Hit rate>", "Stored>", "Refused (too large)>"]}>
              <tbody><For each={v().BuildCache}>{(b) => <tr><td class="main">{b.Proto}</td><td class="n">{b.Entries}</td><td class="n">{b.Size}</td><td class="n">{b.Hits}</td><td class="n">{b.Misses}</td><td class="n main">{b.Rate}</td><td class="n">{b.Puts}</td><td class="n q">{b.Rejected}</td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
        <Show when={v().Warm?.length}>
          <Section id="warmth" title="Where each project is warm" lede="Cold means a runner on that host would keep this kind of cache and keeps none, while another host in the same pool does. A directory on a shared mount counts as kept on every host that mounts it.">
            <Table heads={["Project", ...(v().Hosts ?? []), ""]}>
              <tbody>
                <For each={v().Warm}>
                  {(w) => (
                    <tr>
                      <td class="main"><Name href={w.Link}>{w.Project}</Name></td>
                      <For each={w.Cells}>{(c) => <td>{c.Kept || <span class="mut">{c.Jobs ? "nothing kept" : "-"}</span>}<Show when={c.Note}><small>{c.Note}</small></Show></td>}</For>
                      <td class="nw"><Show when={w.Cold}><Badge tone="warning">{w.Cold}</Badge></Show></td>
                    </tr>
                  )}
                </For>
              </tbody>
            </Table>
            <Show when={v().WarmMore}><p>{v().WarmMore} not shown.</p></Show>
          </Section>
        </Show>
        <Show when={v().Dups?.length}>
          <Section id="dups" title="The same cache on several hosts">
            <Table heads={["Cache", "Kind", "Total>", "Per host"]}>
              <tbody><For each={v().Dups}>{(d) => <tr><td class="main">{d.Identity}</td><td class="q">{d.Kind}</td><td class="n">{d.Total}</td><td><For each={d.Hosts}>{(h) => <div>{h}</div>}</For><Show when={d.Shared}><small>{d.Shared}</small></Show></td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
        <Show when={v().DBs?.length}>
          <Section id="databases" title="Warm databases" lede="A migrated database is a cache keyed by its migrations: a job leases a copy in milliseconds, and only the first job of a new key runs them. Templates live in RAM and the idlest go first when it is short.">
            <For each={v().DBs}>
              {(d) => (
                <div class="sub">
                  <h3>{d.Host} <span class="mut">{d.Engine}, {d.RAM}</span></h3>
                  <p class="mut">{d.Rate}.</p>
                  <Show when={d.Note}><p class="note" data-tone={d.Bad ? "danger" : undefined}>{d.Note}</p></Show>
                  <Show when={d.Templates?.length} fallback={<p class="mut">No template kept.</p>}>
                    <Table heads={["Template key", "Built by", "Size>", "Build time>", "Built>", "Last lease>", "Leases>"]}>
                      <tbody><For each={d.Templates}>{(t) => <tr><td class="main">{t.Name}</td><td>{t.Project}</td><td class="n">{t.Size}</td><td class="n">{t.Build}</td><td class="n q">{t.Built}</td><td class="n q">{t.Last}</td><td class="n">{t.Leases}</td></tr>}</For></tbody>
                    </Table>
                  </Show>
                  <Show when={d.Leases?.length}>
                    <Table heads={["Live lease", "Project", "Job", "Size>", "TTL left>"]}>
                      <tbody><For each={d.Leases}>{(l) => <tr><td class="main">{l.Name}</td><td>{l.Project}</td><td class="q">{l.Holder}</td><td class="n">{l.Size}</td><td class="n">{l.Left}</td></tr>}</For></tbody>
                    </Table>
                  </Show>
                  <Show when={d.Projects?.length}>
                    <Table heads={["Project, 7 d", "Copies (hit)>", "Avg copy>", "Builds>", "Avg build>"]}>
                      <tbody><For each={d.Projects}>{(p) => <tr><td class="main">{p.Project}</td><td class="n">{p.Hits}</td><td class="n">{p.HitMS}</td><td class="n">{p.Builds}</td><td class="n">{p.BuildMS}</td></tr>}</For></tbody>
                    </Table>
                  </Show>
                </div>
              )}
            </For>
          </Section>
        </Show>
        <Show when={v().Prewarm?.length}>
          <Section id="prewarm" title="Pre-warmed base images">
            <Table heads={["Image", "Host", "State", "Last attempt>"]}>
              <tbody><For each={v().Prewarm}>{(p) => <tr><td class="main">{p.Image}</td><td class="q">{p.Host}</td><td classList={{ warn: p.Bad }}>{p.State}</td><td class="n q">{p.When}</td></tr>}</For></tbody>
            </Table>
          </Section>
        </Show>
      </Show>
    </Page>
  );
}
