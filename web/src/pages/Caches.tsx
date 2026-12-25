import { For, Show, untrack } from "solid-js";
import { live } from "../api";
import { warmth } from "../insights";
import { Badge, Name, Page, Section, Table } from "../ui";
import type { BuildCacheProjectRow, CachesPage } from "../types";
import { Copyable } from "./Insights";

export default function Caches() {
  const data = live<CachesPage>(() => "/api/v1/ui/caches");
  const v = () => data.v!;
  const any = () => [v().Warm, v().Dups, v().DBs, v().Prewarm].some((l) => l?.length);
  return (
    <Page title="Caches" data={data} sub="What the pool keeps so the next job starts warm.">
      <Section id="build-cache" title="Build cache"
        lede={v().BuildCache?.length
          ? "Task outputs stored by one CI job and taken by the next, on any runner. Entries and size are on disk now; hits, misses and stores count since the server started. The oldest used go first when the disk is short."
          : "Nothing stored yet. Once a job is connected, what it builds is taken by the next one, on any runner."}>
        <Show when={v().BuildCache?.length}>
          <Table heads={["Protocol", "Entries>", "Size>", "Hits>", "Misses>", "Hit rate>", "Stored>", "Refused (too large)>"]}>
            <tbody><For each={v().BuildCache}>{(b) => <tr><td class="main">{b.Proto}</td><td class="n">{b.Entries}</td><td class="n">{b.Size}</td><td class="n">{b.Hits}</td><td class="n">{b.Misses}</td><td class="n"><Rate of={b} /></td><td class="n">{b.Puts}</td><td class="n q">{b.Rejected}</td></tr>}</For></tbody>
          </Table>
        </Show>
        <Show when={v().BuildCacheProjects?.length}><ByProject rows={v().BuildCacheProjects!} /></Show>
        <Connect open={!v().BuildCache?.length} />
      </Section>
      <Show when={any()} fallback={<p class="empty">No other cache yet. The rest of this page fills in once hosts report project caches, or when <code>silo db</code> or pre-warmed images are set up.</p>}>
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

/** Whose the build cache is. It starts open where the list is short, and stays as its reader left it. */
function ByProject(props: { rows: BuildCacheProjectRow[] }) {
  const start = untrack(() => props.rows.length <= 10);
  return (
    <details class="fix" open={start}>
      <summary>By project ({props.rows.length})</summary>
      <Table label="Build cache by project" heads={["Project", "Protocol", "Entries>", "Size>", "Hits>", "Misses>", "Hit rate>", "Stored>"]}>
        <tbody><For each={props.rows}>{(p) => <tr><td class="main">{p.Project}<Show when={p.Branch}><small>other branches</small></Show></td><td>{p.Proto}</td><td class="n">{p.Entries}</td><td class="n">{p.Size}</td><td class="n">{p.Hits}</td><td class="n">{p.Misses}</td><td class="n"><Rate of={p} /></td><td class="n">{p.Puts}</td></tr>}</For></tbody>
      </Table>
    </details>
  );
}

const Rate = (props: { of: Pick<BuildCacheProjectRow, "Hits" | "Misses" | "Rate"> }) => (
  <Show when={warmth(props.of) !== "cold"} fallback={<span class="mut">no hit yet</span>}>
    <span class={warmth(props.of) === "warm" ? "badge good" : "main"}>{props.of.Rate}</span>
  </Show>
);

// The address of this page is the server's: the best guess at what the jobs reach it by.
const HOOK = [
  ["The server", `environment = ["SILO_URL=${location.origin}"]`],
  ["Before a job", `pre_build_script = 'eval "$(silo hook env)"'`],
  ["After it", `post_build_script = "silo hook post-build || true"`],
] as const;
const TOOLS = [
  ["The server", `export SILO_URL="${location.origin}"`, ""],
  ["Go", `export GOCACHEPROG="silo gocacheprog"`, "Go 1.24 or newer."],
  ["Gradle", "silo gradle init", "Writes an init script into the Gradle home. It does nothing outside CI."],
  ["Rust, C++", `export RUSTC_WRAPPER=sccache SCCACHE_WEBDAV_ENDPOINT="$SILO_URL/sccache" SCCACHE_WEBDAV_USERNAME=silo SCCACHE_WEBDAV_PASSWORD="$CI_JOB_TOKEN"`, "sccache stops the build when it cannot reach the server. The hook above asks first."],
  ["Turborepo", `export TURBO_API="$SILO_URL" TURBO_TEAM=silo TURBO_TOKEN="$CI_JOB_TOKEN"`, ""],
  ["Any step", "silo memo --key-files 'web/**' --out web/dist -- npm --prefix web run build", "Skipped when it passed on the same files before, and web/dist is put back. Put your own files and command."],
] as const;

/** How to connect a runner or a project. It starts open where nothing is connected, and does not close on who reads it once something is. */
function Connect(props: { open: boolean }) {
  const start = untrack(() => props.open);
  return (
    <details class="fix" open={start}>
      <summary>Connect a runner or project</summary>
      <p class="mut">The server needs <code>build_cache</code> in the configuration <code>silo serve</code> reads, and the job needs the <code>silo</code> binary. Check that jobs reach the server at the address given here.</p>
      <div class="sub">
        <h3>Every job of a runner</h3>
        <p class="mut">Under <code>[[runners]]</code> in its <code>config.toml</code>; no project has to change. It finds Go, Gradle, Cargo and Turborepo by their files. With the Docker executor, add <code>"/usr/local/bin/silo:/usr/local/bin/silo:ro"</code> to its <code>volumes</code>.</p>
        <dl class="setup"><For each={HOOK}>{([name, text]) => <div><dt>{name}</dt><dd><Copyable line text={text} what={name} /></dd></div>}</For></dl>
      </div>
      <div class="sub">
        <h3>One project</h3>
        <p class="mut">In the <code>script</code> of a job, before the build: the first line and the one for its tool.</p>
        <dl class="setup"><For each={TOOLS}>{([name, text, note]) => <div><dt>{name}</dt><dd><Copyable line text={text} what={name} /><Show when={note}><small>{note}</small></Show></dd></div>}</For></dl>
      </div>
    </details>
  );
}
