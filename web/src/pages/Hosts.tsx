import { createMemo, createSignal, For, Show } from "solid-js";
import { live } from "../api";
import { plural } from "../format";
import { pick } from "../filter";
import { param, setParams } from "../router";
import type { HostsPage, ServersPage } from "../types";
import { Alerts, Badge, Choice, MeterBar, Page, Section, Spark, Table } from "../ui";
import { RANGES, ServerCard } from "./Server";

const ALERTS = 12;

export default function Hosts() {
  const data = live<HostsPage>(() => "/api/v1/ui/hosts", "Host");
  const servers = live<ServersPage>(() => `/api/v1/ui/servers?hours=${param("range") || 1}`, "Host", ["gen"]);
  const v = () => data.v!;
  const groups = () => Object.keys(data.v?.Groups ?? {}).sort();
  const seen = createMemo(() => pick(data.v?.Rows ?? [], data.v?.Alerts ?? [], data.v?.Groups ?? {}, param("group"), param("q")));
  const crit = () => seen().rows.filter((r) => r.Crit > 0).length;
  const total = () => data.v?.Rows?.length ?? 0;
  const [all, setAll] = createSignal(false);
  return (
    <Page
      title="Servers"
      data={data}
      sub={<Show when={data.v}>{plural(total(), "server")}<Show when={seen().rows.length !== total()}>, {seen().rows.length} shown</Show><Show when={crit()}>, <span class="warn">{crit()} with a critical alert</span></Show></Show>}
      controls={
        <form onSubmit={(e) => e.preventDefault()}>
          <Choice label="Load of the last" value={(param("range") || "1") as "1"} of={RANGES} set={(r) => setParams({ range: r === "1" ? "" : r })} />
          <Show when={groups().length}>
            <label class="vh" for="group">Group</label>
            <select id="group" value={param("group")} onChange={(e) => setParams({ group: e.currentTarget.value })}>
              <option value="">All groups</option><For each={groups()}>{(g) => <option value={g}>{g}</option>}</For>
            </select>
          </Show>
          <label class="vh" for="q">Host name</label>
          <input id="q" type="search" value={param("q")} onInput={(e) => setParams({ q: e.currentTarget.value })} placeholder="Host name" spellcheck={false} autocomplete="off" />
        </form>
      }
    >
      <Show when={v().Notice || v().Missing?.length || v().Failures?.length || (param("group") && !v().Groups?.[param("group")])}>
        <div class="notes">
          <Show when={param("group") && !v().Groups?.[param("group")]}><p class="note" data-tone="danger">No group {param("group")} in fleet.yaml.</p></Show>
          <Show when={v().Notice}><p class="note" data-tone="danger">{v().Notice}</p></Show>
          <For each={v().Missing}>{(m) => <p class="note">Host {m}: no readable scan.</p>}</For>
          <For each={v().Failures}>{(f) => <p class="note" data-tone="danger">Alert webhook {f.Webhook} did not take its {f.Event} message for {f.Key} ({f.When}): {f.Error}. {plural(f.Pending, "message")} waiting.</p>}</For>
        </div>
      </Show>
      <Show when={servers.v}>
        {(s) => (
          <div class="servers">
            <For each={s().Servers.filter((x) => seen().rows.some((r) => r.Host === x.Host))}>{(x) => <ServerCard s={x} from={Date.parse(s().From) / 1000} to={Date.parse(s().To) / 1000} hours={s().Hours} tick={servers.since()} link brief={s().Servers.length > 1} />}</For>
          </div>
        )}
      </Show>
      <Show when={v().Figures?.length}>
        <dl class="figs"><For each={v().Figures}>{(f) => <div><dt>{f.Label}</dt><dd>{f.Value}</dd><dd>{f.Note}</dd></div>}</For></dl>
      </Show>
      <Show when={seen().alerts.length}>
        <Section id="attention" title="Needs attention">
          <Alerts of={all() ? seen().alerts : seen().alerts.slice(0, ALERTS)} />
          <Show when={seen().alerts.length > ALERTS}><button type="button" class="toggle" onClick={() => setAll(!all())}>{all() ? "Show fewer" : `Show all ${seen().alerts.length}`}</button></Show>
        </Section>
      </Show>
      <Section id="disks" title="Disk space">
        <div class="key" aria-hidden="true"><span class="used">used</span><span class="free">free</span><span class="keep">reserve: cleanup starts when free space drops below it</span></div>
        <Show when={seen().rows.length} fallback={<p class="empty"><Show when={total()} fallback={<>No host has sent a scan yet. Join one with <code>silo join</code>, then run <code>silo scan</code> on it.</>}>No host matches.</Show></p>}>
          <Table heads={["Host", "Worst disk", "Used, 10 days", "Free / reserve>", "Days to full>", "Alerts", "Last cleanup", "Scan age>"]}>
            <tbody>
              <For each={seen().rows}>
                {(r) => (
                  <tr>
                    <td class="nw"><a class="main" href={`/hosts/${encodeURIComponent(r.Host)}`}>{r.Host}</a><Show when={r.Drift || r.Flags?.length}><div class="badges"><Show when={r.Drift}><Badge tone="warning">silo {r.Version || "version unknown"}, not the server's</Badge></Show><For each={r.Flags}>{(f) => <Badge tone="warning">{f}</Badge>}</For></div></Show></td>
                    <td><Show when={r.Mount} fallback="-"><span class="disk"><span><span>{r.Mount}</span><span>{Math.round(r.UsedPct)}% used</span></span><MeterBar of={r.Meter} /></span></Show></td>
                    <td><Show when={r.Spark} fallback={<span class="mut">-</span>}>{(s) => <Spark of={s()} />}</Show></td>
                    <td class="n" classList={{ warn: r.Hot }}>{r.FreeKeep}</td><td class="n">{r.Days}</td>
                    <td class="nw"><span class="badges"><Show when={r.Crit}><Badge tone="danger">{r.Crit} crit</Badge></Show><Show when={r.Warn}><Badge tone="warning">{r.Warn} warn</Badge></Show><Show when={!r.Crit && !r.Warn}><span class="mut">none</span></Show></span></td>
                    <td class={`nw ${r.CleanupFailed ? "warn" : "q"}`}>{r.Cleanup}</td>
                    <td class={`n ${r.Stale ? "warn" : "q"}`}>{r.Age}</td>
                  </tr>
                )}
              </For>
            </tbody>
          </Table>
        </Show>
      </Section>
      <Show when={v().Services?.length}>
        <Section id="services" title="Shared services" lede="Used by several hosts. Measured only: cleanup never touches them and they count against no owner's budget.">
          <Table heads={["Service", "Kind", "Host", "Where", "Size>", "Growth, 7 d>", "Used by"]}>
            <tbody><For each={v().Services}>{(s) => <tr><td class="main">{s.Name}</td><td class="q">{s.Kind}</td><td class="nw">{s.Host}</td><td class="q">{s.Where}</td><td class="n">{s.Size}</td><td class="n q">{s.Rate}</td><td class="q">{s.UsedBy}</td></tr>}</For></tbody>
          </Table>
        </Section>
      </Show>
    </Page>
  );
}
