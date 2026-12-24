import { For, Show } from "solid-js";
import { dur, plural, split } from "../format";
import type { Server } from "../types";
import { inLine } from "./Live";

const SHOWN = 3;

/** The one question before pushing: would my job start now. Then what holds the slots, and nothing else. */
export function Status(props: { of: Server[]; tick: number }) {
  const shown = () => props.of.filter((s) => s.Fresh && (s.Slots || s.Running.length));
  const slots = () => shown().reduce((a, s) => a + s.Slots, 0);
  const jobs = () => shown().flatMap((s) => s.Running.map((j) => ({ ...j, host: s.Host })));
  const line = () => shown().reduce((a, s) => a + (inLine(s) ? s.Waiting : 0), 0);
  const free = () => Math.max(0, slots() - jobs().length);
  const full = () => shown().filter(inLine).map((s) => s.Host);
  const say = () => {
    if (line()) return `${plural(line(), "job")} waiting${shown().length > 1 ? ` for ${full().length === 1 ? full()[0] : `${full().length} servers`}` : ""}`;
    if (!free() && jobs().length) return "All busy, nobody waiting";
    const one = shown().length === 1 ? shown()[0]!.Host : "";
    if (!jobs().length) return one ? `${one} is free` : "All servers are free";
    return `${plural(free(), "slot")} free${one ? ` on ${one}` : ""}`;
  };
  const next = () => (free() ? (line() ? "The other servers have free slots." : (shown().length === 1 ? "A job for this server starts right away." : "A new job starts right away.")) : line() ? "A new job goes to the end of the line." : "A new job starts when one of these ends.");
  return (
    <Show when={shown().length}>
      <section class="screen status" data-line={line() > 0 || undefined} aria-label="Runners now">
        <div><h2>{say()}</h2><p>{next()}</p></div>
        <Show when={jobs().length}>
          <ul>
            <For each={jobs().slice(0, SHOWN)}>
              {(j) => (
                <li>
                  <a href={j.PipelineID ? `/?open=${j.PipelineID}` : undefined} title={`Job #${j.ID} on ${j.host}`}><i /><b>{split(j.Project)[0] || `#${j.ID}`}</b><span>{j.Name}</span><time>{dur(j.RunS + props.tick)}</time></a>
                </li>
              )}
            </For>
            <Show when={jobs().length > SHOWN}><li><a href="/hosts">and {jobs().length - SHOWN} more running</a></li></Show>
          </ul>
        </Show>
      </section>
    </Show>
  );
}
