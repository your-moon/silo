import { createMemo, createSignal, For, type JSX, Match, onCleanup, Show, Switch } from "solid-js";
import { live } from "../api";
import { copyText } from "../copy";
import { dur, num, plural, size } from "../format";
import { figure, hours, once, share } from "../insights";
import type { InsightsPage, Waste } from "../types";
import { Name, Page, Section, Table } from "../ui";

export default function Insights() {
  const data = live<InsightsPage>(() => "/api/v1/ui/insights", "Key");
  const v = () => data.v!;
  const ranked = () => v().Ranked ?? [];
  const keys = createMemo(() => (data.v?.Ranked ?? []).map((w) => w.Key)); // by name, so that a section stays when its figure changes
  return (
    <Page title="Insights" data={data} sub="What CI wasted in the last 7 days, the most time first, and what to change about it.">
      <Show when={!v().Named}>
        <p class="note">Flaky jobs, copies and jobs in the wrong line need job names from GitLab. Start <code>silo serve</code> with <code>--gitlab-token-file</code> to see them.</p>
      </Show>
      <Show when={ranked().length} fallback={<p class="empty">Nothing on record was wasted in the last 7 days.</p>}>
        <dl class="figs"><For each={ranked()}>{(w) => <Figure of={w} />}</For></dl>
        <For each={keys()}>
          {(k) => (
            <Switch>
              <Match when={k === "queue"}><Queued v={v()} /></Match>
              <Match when={k === "flaky"}><Flaky v={v()} /></Match>
              <Match when={k === "copies"}><Copies v={v()} /></Match>
              <Match when={k === "cache"}><Caches v={v()} /></Match>
              <Match when={k === "unowned"}><Unowned v={v()} /></Match>
            </Switch>
          )}
        </For>
      </Show>
    </Page>
  );
}

function Figure(props: { of: Waste }) {
  const f = () => figure(props.of);
  return <div><dt>{f()[0]}</dt><dd>{f()[1]}</dd><dd>{f()[2]}</dd></div>;
}

type Part = { v: InsightsPage };

const HostLink = (props: { name: string }) => <a href={`/hosts/${encodeURIComponent(props.name)}`}>{props.name}</a>;
const PipelineLink = (props: { id: number }) => <Show when={props.id > 0} fallback="-"><a href={`/?open=${props.id}`}>#{props.id}</a></Show>;
const More = (props: { n: number; one: string }): JSX.Element => <Show when={props.n}><p>{plural(props.n, `more ${props.one}`)} not shown.</p></Show>;
/** A job by its name, and under it whose it is. */
const JobCell = (props: { job: string; project: string; link: string }) => <td class="long"><span class="main">{props.job}</span><small><Name href={props.link}>{props.project}</Name></small></td>;

const Queued = (props: Part) => (
  <Section id="queue" title="Waiting for a runner"
    lede={<Show when={props.v.Worst}>{(w) => <>Most of it, {hours(w().TotalS)}, was spent on <a href="/queue">{w().Runner}</a> on <HostLink name={w().Host} />, where 1 in 10 jobs waited over {dur(w().P90S)}.</>}</Show>}>
    <Show when={props.v.Lanes?.length}>
      <div class="sub">
        <h3>Short jobs in a long line</h3>
        <p class="mut">These run for a minute or less and stand behind long ones. On a runner kept for short jobs, picked by its tag, they would not.</p>
        <Table heads={["Job", "Waited for", "Runs>", "Takes>", "1 in 10 waited over>", "Waited in all>"]} drop="2 3">
          <tbody>
            <For each={props.v.Lanes}>
              {(l) => (
                <tr>
                  <JobCell job={l.Job} project={l.Project} link={l.Link} />
                  <td>{l.Runner}<small><HostLink name={l.Host} /></small></td>
                  <td class="n q">{num(l.Runs)}</td><td class="n">{dur(l.P50S)}</td><td class="n">{dur(l.WaitP90S)}</td><td class="n main">{hours(l.WaitS)}</td>
                </tr>
              )}
            </For>
          </tbody>
        </Table>
        <More n={props.v.LanesMore} one="job" />
      </div>
    </Show>
  </Section>
);

const Flaky = (props: Part) => (
  <Section id="flaky" title="Flaky jobs" lede="They failed and passed on the same commit, so the failure said nothing about the code. The time is what the failed runs took on a runner.">
    <Table heads={["Job", "Example", "Failed for nothing>", "Of its runs>", "Time lost>"]} drop="2">
      <tbody>
        <For each={props.v.Flaky}>
          {(f) => (
            <tr>
              <JobCell job={f.Job} project={f.Project} link={f.Link} />
              <td class="q"><PipelineLink id={f.ExamplePipelineID} /></td>
              <td class="n">{num(f.Flakes)}</td><td class="n q">{share(f.FlakeRate)} of {num(f.Runs)}</td><td class="n main">{hours(f.WastedS)}</td>
            </tr>
          )}
        </For>
      </tbody>
    </Table>
    <More n={props.v.FlakyMore} one="job" />
  </Section>
);

const Copies = (props: Part) => (
  <Section id="copies" title="The same commit twice" lede="Several pipelines ran the same jobs on one commit at the same time. The time is what the copies took on a runner.">
    <Table heads={["Project", "Example", "What to change", "Commits>", "Time lost>"]} drop="2">
      <tbody>
        <For each={props.v.Copies}>
          {(c) => (
            <tr>
              <td class="main"><Name href={c.Link}>{c.Project}</Name></td><td class="q"><PipelineLink id={c.ExamplePipelineID} /></td>
              <td class="long">{once(c)}</td><td class="n">{num(c.Commits)}</td><td class="n main">{hours(c.S)}</td>
            </tr>
          )}
        </For>
      </tbody>
    </Table>
    <More n={props.v.CopiesMore} one="project" />
  </Section>
);

const Caches = (props: Part) => (
  <Section id="caches" title="Caches cleared or cold"
    lede={<>A cache that is gone is a cold build for the next job.<Show when={props.v.Copied}> {plural(props.v.Copied, "cache is", "caches are")} kept on several hosts, which takes {size(props.v.CopyBytes)} beyond the largest copy of each: see <a href="/caches">Caches</a>.</Show></>}>
    <Show when={props.v.Evicted?.length}>
      <Table heads={["Host", "Evictions>", "Cleared>"]}>
        <tbody><For each={props.v.Evicted}>{(e) => <tr><td class="main"><HostLink name={e.Host} /></td><td class="n">{num(e.Evictions)}</td><td class="n main">{size(e.Bytes)}</td></tr>}</For></tbody>
      </Table>
    </Show>
    <Show when={props.v.Cold?.length}>
      <div class="sub">
        <h3>Cold starts</h3>
        <p class="mut">The project ran on this host, which kept nothing for it, while another host of the same pool did.</p>
        <Table heads={["Project", "Cold on", "Missing"]}>
          <tbody><For each={props.v.Cold}>{(c) => <tr><td class="main"><Name href={c.Link}>{c.Project}</Name></td><td><HostLink name={c.Host} /></td><td class="q">{c.Kind}</td></tr>}</For></tbody>
        </Table>
        <More n={props.v.ColdMore} one="start" />
      </div>
    </Show>
  </Section>
);

const Unowned = (props: Part) => (
  <Section id="unowned" title="Disk nobody owns" lede="No owner rule matches these, so cleanup leaves them alone however full the disk is.">
    <Table heads={["Item", "Kind", "Host", "Size>"]} drop="2">
      <tbody><For each={props.v.Unowned}>{(u) => <tr><td class="main long">{u.Name}</td><td class="q">{u.Kind}</td><td><HostLink name={u.Host} /></td><td class="n main">{size(u.Size)}</td></tr>}</For></tbody>
    </Table>
    <More n={props.v.UnownedMore} one="item" />
    <div class="sub">
      <h3>Rules for fleet.yaml</h3>
      <p class="mut">Put a team or project where it says CHANGE-ME.</p>
      <Copyable text={props.v.OwnersYAML} />
    </div>
  </Section>
);

function Copyable(props: { text: string }) {
  let pre!: HTMLPreElement;
  let timer = 0;
  const [said, setSaid] = createSignal("");
  const copy = async () => {
    setSaid((await copyText(pre)) ? "Copied" : "Selected, press Ctrl+C");
    clearTimeout(timer);
    timer = window.setTimeout(() => setSaid(""), 2500);
  };
  onCleanup(() => clearTimeout(timer));
  return (
    <div class="copy">
      <pre ref={pre} tabindex="0">{props.text}</pre>
      <button type="button" onClick={copy}><span aria-live="polite">{said() || "Copy"}</span></button>
    </div>
  );
}
