import { createSignal, For, Show } from "solid-js";
import { live } from "../api";
import { param, setParams } from "../router";
import type { Disk, HostPage, Item, ServersPage } from "../types";
import { Alerts, Badge, Choice, DiskChart, MeterBar, Name, Page, Section, Table } from "../ui";
import { RANGES, ServerCard } from "./Server";

export default function Host(props: { name: string }) {
  const data = live<HostPage>(() => `/api/v1/ui/hosts/${encodeURIComponent(props.name)}`, "Name");
  const now = live<ServersPage>(() => `/api/v1/ui/servers?host=${encodeURIComponent(props.name)}&hours=${param("range") || 1}`, "Host", ["gen"]);
  const v = () => data.v!;
  const [warns, setWarns] = createSignal(false);
  return (
    <Page
      title={props.name}
      data={data}
      missing={`No host named ${props.name} has sent a scan.`}
      sub={
        <Show when={data.v}>
          Scanned {v().Age} ago<Show when={v().HasAgent}>. silo {v().Version || "of an unknown version"}, config {v().ConfigSrc} {v().ConfigSHA}, mode {v().Mode}</Show><Show when={v().Auth}>, {v().Auth}</Show>.
          <Show when={v().Hardware}> Hardware: {v().Hardware}.</Show>
        </Show>
      }
      controls={<Show when={data.v}><Choice label="Load of the last" value={(param("range") || "1") as "1"} of={RANGES} set={(r) => setParams({ range: r === "1" ? "" : r })} /><div class="badges"><Show when={v().Stale}><Badge tone="danger">stale</Badge></Show><Show when={v().HasAgent && v().Mode && v().Mode !== "auto"}><Badge tone="warning">{v().Mode}</Badge></Show></div></Show>}
    >
      <Show when={now.v?.Servers[0]}>
        {(s) => <ServerCard s={s()} from={Date.parse(now.v!.From) / 1000} to={Date.parse(now.v!.To) / 1000} hours={now.v!.Hours} tick={now.since()} />}
      </Show>
      <Show when={v().Notes?.length}><div class="notes"><For each={v().Notes}>{(n) => <p class="note">{n}</p>}</For></div></Show>
      <Section id="alerts" title="Alerts">
        <Show when={v().Alerts?.length} fallback={<p>No alerts.</p>}><Alerts of={v().Alerts!} /></Show>
        <Show when={v().Partial}><p>The last scan could not read everything, so sizes are lower bounds.</p></Show>
        <Show when={v().Warns?.length}>
          <button type="button" class="toggle" aria-expanded={warns()} onClick={() => setWarns(!warns())}>{warns() ? "Hide" : "Show"} {v().Warns!.length} scan {v().Warns!.length === 1 ? "warning" : "warnings"}</button>
          <Show when={warns()}><div class="notes"><For each={v().Warns}>{(w) => <p class="note">{w}</p>}</For></div></Show>
        </Show>
      </Section>

      <Section id="disks" title="Disks"><For each={v().Disks}>{(d) => <Volume d={d} />}</For></Section>

      <Section id="cleanup" title="Cleanup">
        <Show when={v().HasCheck}><p classList={{ warn: v().CheckBad }}>{v().CheckText}.</p></Show>
        <Show when={v().HasCleanup} fallback={<p>No eviction has run on this host yet{v().HasCheck ? "" : ", and no check is on record: the cleanup timer may not have run since this version was installed"}.</p>}>
          <p classList={{ warn: v().CleanupFailed }}>Last eviction {v().CleanupWhen} ago: {v().CleanupSummary}.</p>
          <Show when={v().CleanupActions?.length}><ul class="list q"><For each={v().CleanupActions}>{(a) => <li><span>{a}</span></li>}</For></ul></Show>
        </Show>
        <div class="sub">
          <h3>Cleanup plan</h3>
          <For each={v().Plans}>
            {(p) => (
              <Show when={p.Over} fallback={<p class="mut"><b>{p.Mount}</b>: above its reserve, nothing to do.</p>}>
                <p><b>{p.Mount}</b>: {Math.round(p.Pct)}% used, {p.Keeps}. Free {p.Need} to get back above the reserve. Proposed: {p.Reclaim}, projected {Math.round(p.Projected)}% used. <Show when={!p.Reachable}><span class="warn">Not reachable without touching protected items: {p.Gap} short.</span></Show></p>
                <Picks of={p.Picked} owner />
                <p class="lede">{p.Protected} items ({p.ProtectedSize}) are protected: keep rules, in use, or recent. Cleanup does this by itself, every 5 minutes, only while the disk is below its reserve. On the host, <code>silo apply</code> shows it as a dry run and <code>sudo silo apply --yes</code> does it.</p>
              </Show>
            )}
          </For>
          <For each={v().BudgetPlans}>
            {(b) => (
              <>
                <p><b>{b.Owner}</b> holds {b.Total} against a budget of {b.Max}: free {b.Need}; proposed {b.Reclaim} of its own least recently used items. <Show when={!b.Reachable}><span class="warn">Not reachable without touching protected items: {b.Gap} short.</span></Show></p>
                <Picks of={b.Picked} />
                <p class="lede">On the host, <code>silo apply --budgets</code> shows it as a dry run and <code>sudo silo apply --budgets --yes</code> does it.</p>
              </>
            )}
          </For>
        </div>
      </Section>

      <Show when={v().Owners?.length}>
        <Section id="owners" title="Owners against budget">
          <Table heads={["Owner", "Total>", "Budget>", "Of budget", "Growth, 7 d>", ""]}>
            <tbody>
              <For each={v().Owners}>
                {(o) => (
                  <tr>
                    <td class="main"><Name href={o.Link}>{o.Owner}</Name></td><td class="n">{o.Total}</td><td class="n q">{o.Max}</td>
                    <td style={{ width: "22%" }}><Show when={o.HasMax}><span class="bar" data-over={o.Flag ? "hard" : o.Over ? "" : undefined}><i style={{ width: `${o.Share}%` }} /></span></Show></td>
                    <td class="n q">{o.Rate}</td><td classList={{ warn: o.Flag }}>{o.Over}</td>
                  </tr>
                )}
              </For>
            </tbody>
          </Table>
          <Show when={v().OwnersMore}><p>{v().OwnersMore}</p></Show>
        </Section>
      </Show>

      <Section id="growers" title="Fastest growers">
        <Show when={v().Growers?.length} fallback={<p>{v().NoHistory ? "Only one scan so far. Growth shows from the second one on." : "Nothing on this host grew since the earlier scans."}</p>}>
          <Table drop="2 4" heads={["Item", "Owner", "Size>", "vs previous>", "vs 7 days>"]}>
            <tbody><For each={v().Growers}>{(g) => <tr><td class="long">{g.Name}</td><td class="q">{g.Owner}</td><td class="n">{g.Size}<Show when={g.SizeNote}><small>{g.SizeNote}</small></Show></td><td class="n q">{g.Prev}</td><td class="n main">{g.Week}</td></tr>}</For></tbody>
          </Table>
        </Show>
      </Section>

      <Section id="orphans" title="Orphans" lede="Dangling volumes, untagged images and build cache nothing reused.">
        <Show when={v().Orphans?.length} fallback={<p>None.</p>}>
          <Table drop="2 3" heads={["Item", "Kind", "Owner", "Size>", "Age>"]}>
            <tbody><For each={v().Orphans}>{(o) => <tr><td class="long">{o.Name}</td><td class="q nw">{o.Kind}</td><td>{o.Owner}</td><td class="n">{o.Size}</td><td class="n q">{o.Age}</td></tr>}</For></tbody>
          </Table>
        </Show>
      </Section>
    </Page>
  );
}

const Picks = (props: { of: Item[] | null; owner?: boolean }) => (
  <Show when={props.of?.length}>
    <Table heads={["Item", ...(props.owner ? ["Owner"] : []), "Why this one", "Cost to the next build", "Reclaim>"]}>
      <tbody><For each={props.of}>{(c) => <tr><td class="long">would evict {c.Name}</td><Show when={props.owner}><td>{c.Owner}</td></Show><td class="q">{c.Why}</td><td class="q">{c.Cost}</td><td class="n main">{c.Size}</td></tr>}</For></tbody>
    </Table>
  </Show>
);

const Volume = (props: { d: Disk }) => (
  <div class="sub">
    <div class="vol" classList={{ flat: !props.d.Chart }}>
      <div>
        <h3>{props.d.Mount} <span class="mut">{props.d.FS}</span></h3>
        <p class="big-n" classList={{ warn: props.d.Below }}>{props.d.Free} free <small>of {props.d.Size}, {Math.round(props.d.Pct)}% used</small></p>
        <MeterBar of={props.d.Meter} />
        <div class="key" aria-hidden="true" data-below={props.d.Below || undefined}><span class="used">used</span><span class="free">free</span><Show when={props.d.Meter.Keep}><span class="keep">reserve</span></Show></div>
        <dl class="facts">
          <dt>Used</dt><dd>{props.d.Used} <span class="mut">{props.d.Delta}</span></dd>
          <Show when={props.d.Keeps}><dt>Reserve</dt><dd classList={{ warn: props.d.Below }}>{props.d.Keeps}{props.d.Below ? ": below it, cleanup is running" : ""}</dd></Show>
          <Show when={props.d.Rate7d}><dt>Growth</dt><dd>{props.d.Rate24h} over 24 h, {props.d.Rate7d} over 7 d</dd><dt>Days until full</dt><dd>{props.d.DaysFull} <span class="mut">at the 7 d rate</span></dd></Show>
          <Show when={props.d.Evicted}><dt>Evicted, 7 d</dt><dd>{props.d.Evicted}</dd></Show>
        </dl>
      </div>
      <Show when={props.d.Chart}>{(c) => <div><DiskChart of={c()} /></div>}</Show>
    </div>
    <Table drop="2 3 4" heads={["Top items", "Kind", "Owner", "", "Size>", "Last used"]}>
      <tbody>
        <For each={props.d.Top}>
          {(t) => (
            <tr>
              <td class="long">{t.Name}</td><td class="q nw">{t.Kind}</td><td classList={{ warn: t.Owner === "unknown" }}><Name href={t.Link}>{t.Owner}</Name></td>
              <td><span class="bar"><i style={{ width: `${t.Share}%` }} /></span></td>
              <td class="n">{t.Size}<Show when={t.SizeNote}><small>{t.SizeNote}</small></Show></td><td class="q">{t.Age}<Show when={t.AgeNote}><small>{t.AgeNote}</small></Show></td>
            </tr>
          )}
        </For>
      </tbody>
    </Table>
  </div>
);
