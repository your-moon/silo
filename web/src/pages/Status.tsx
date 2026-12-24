import { For, Show } from "solid-js";
import { dur, plural, split, jobRef } from "../format";
import type { Server, WaitingPage } from "../types";
import { headline, unknown } from "../waiting";
import { inLine } from "./Live";
import { Waiting } from "./Waiting";

const SHOWN = 3;

/** The one question before pushing: would my job start now. Then what holds the slots, and what waits for one. */
export function Status(props: { of: Server[]; tick: number; waiting?: WaitingPage; since: number }) {
  const shown = () => props.of.filter((s) => s.Fresh && (s.Slots || s.Running.length));
  const slots = () => shown().reduce((a, s) => a + s.Slots, 0);
  const jobs = () => shown().flatMap((s) => s.Running.map((j) => ({ ...j, host: s.Host })));
  const line = () => shown().reduce((a, s) => a + (inLine(s) ? s.Waiting : 0), 0);
  const free = () => Math.max(0, slots() - jobs().length);
  const full = () => shown().filter(inLine).map((s) => s.Host);
  /** GitLab's list when it was heard a moment ago, else only what the runners counted. */
  const listed = () => (headline(props.waiting) ? props.waiting : undefined);
  const counted = () => (props.waiting?.Known ? 0 : line());
  const late = () => !!listed() || counted() > 0;
  /** Other teams' jobs in line: not listed, but "nobody waiting" would be untrue. */
  const others = () => (props.waiting?.Known ? props.waiting.Others : 0);
  const say = () => {
    if (listed()) return headline(props.waiting);
    if (counted()) return `${plural(counted(), "job")} waiting${shown().length > 1 ? ` for ${full().length === 1 ? full()[0] : `${full().length} servers`}` : ""}`;
    if (!free() && jobs().length) return others() ? "All busy" : "All busy, nobody waiting";
    const one = shown().length === 1 ? shown()[0]!.Host : "";
    if (!jobs().length) return one ? `${one} is free` : "All servers are free";
    return `${plural(free(), "slot")} free${one ? ` on ${one}` : ""}`;
  };
  const next = () => {
    if (!shown().length) return "No server has reported in the last few minutes.";
    const behind = listed() ? listed()!.Waiting > 0 : counted() > 0;
    if (!free() && others()) return "A new job goes to the end of the line, behind other teams' jobs.";
    if (!free()) return behind ? "A new job goes to the end of the line." : "A new job starts when one of these ends.";
    if (behind) return listed() ? `${plural(free(), "slot")} free, but not for every job.` : "The other servers have free slots.";
    return shown().length === 1 ? "A job for this server starts right away." : "A new job starts right away.";
  };
  return (
    <Show when={shown().length || listed()}>
      <section class="screen status" data-line={late() || undefined} aria-label="Runners now">
        <div><h2>{say()}</h2><p>{next()}</p><Show when={counted() && unknown(props.waiting)}>{(why) => <p>{why()}</p>}</Show></div>
        <Show when={jobs().length}>
          <ul>
            <For each={jobs().slice(0, SHOWN)}>
              {(j) => (
                <li>
                  <a href={j.PipelineID ? `/?open=${j.PipelineID}` : undefined} title={`Job ${jobRef(j.ID)} on ${j.host}`}><i /><b>{split(j.Project)[0] || jobRef(j.ID)}</b><span>{j.Name}</span><time>{dur(j.RunS + props.tick)}</time></a>
                </li>
              )}
            </For>
            <Show when={jobs().length > SHOWN}><li><a href="/hosts">and {jobs().length - SHOWN} more running</a></li></Show>
          </ul>
        </Show>
        <Show when={listed()}>{(w) => <Waiting of={w()} tick={props.since} />}</Show>
      </section>
    </Show>
  );
}
