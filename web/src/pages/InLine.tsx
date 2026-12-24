import { createSignal, For, Show } from "solid-js";
import { dur, plural, split } from "../format";
import type { Change, Neighbour, Pipeline, PipelineDetail } from "../types";

const SHOWN = 3;

/** The pipelines in line around one: who held the slots while it waited, and who waited while it held them. */
export function InLine(props: { d: PipelineDetail; c: Change; p: Pipeline }) {
  return (
    <>
      <Show when={props.d.Ahead.length}>
        <Side title="Ahead of it" say="held a slot while it waited" of={props.d.Ahead} c={props.c} />
      </Show>
      <Show when={props.d.Behind.length} fallback={<section class="side"><h3>Behind it</h3><p>{props.p.Running ? "Nobody yet. A job shows here once a runner has taken it." : "Nobody waited for it."}</p></section>}>
        <Side title="Behind it" say="waited while it ran" of={props.d.Behind} c={props.c} />
      </Show>
    </>
  );
}

function Side(props: { title: string; say: string; of: Neighbour[]; c: Change }) {
  const [all, setAll] = createSignal(false);
  const own = (n: Neighbour) => props.c.Pipelines.some((p) => p.ID === n.PipelineID);
  const where = (n: Neighbour) => [n.Title && split(n.Project)[0], n.MR ? `!${n.MR}` : n.PipelineID ? `#${n.PipelineID}` : ""].filter(Boolean).join(" ");
  return (
    <section class="side">
      <h3>{props.title}<span>{plural(props.of.length, "pipeline")} {props.say}</span></h3>
      <ol>
        <For each={all() ? props.of : props.of.slice(0, SHOWN)}>
          {(n) => (
            <li>
              <a href={n.PipelineID ? `/?open=${n.PipelineID}` : undefined}>
                <span><b>{n.Title || split(n.Project)[0]}</b><small>{own(n) ? `this change, #${n.PipelineID}` : where(n)}<Show when={n.By}> by {n.By}</Show></small></span>
                <time>{dur(n.S)}</time>
              </a>
            </li>
          )}
        </For>
      </ol>
      <Show when={props.of.length > SHOWN}><button type="button" class="text" aria-expanded={all()} onClick={() => setAll(!all())}>{all() ? "Show fewer" : `Show all ${props.of.length}`}</button></Show>
    </section>
  );
}
