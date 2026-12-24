import { createMemo, createSignal, For, Show } from "solid-js";
import { ago, dur, split } from "../format";
import type { WaitingGroup, WaitingPage } from "../types";
import { byReason, names, reason, shown } from "../waiting";

/** Which jobs wait, a row per pipeline: what never starts first, then the oldest. */
export function Waiting(props: { of: WaitingPage; tick: number }) {
  const [all, setAll] = createSignal(false);
  const list = createMemo(() => shown(props.of.Groups, all()));
  const never = createMemo(() => byReason(list().stuck));
  return (
    <div class="waiting">
      {/* by sentence, so that a block and the focus in it stay when its rows change */}
      <For each={never().map((s) => s.say)}>
        {(say) => (
          <section class="never">
            <h3>{say}</h3>
            <ul><For each={never().find((s) => s.say === say)?.of}>{(g) => <Row g={g} tick={props.tick} />}</For></ul>
          </section>
        )}
      </For>
      <Show when={list().line.length}>
        <section>
          <h3 classList={{ vh: !list().stuck.length }}>Waiting for a runner</h3>
          <ul><For each={list().line}>{(g) => <Row g={g} tick={props.tick} say={reason(g)} />}</For></ul>
        </section>
      </Show>
      <p>
        <Show when={list().more > 0 || all()}>
          <button type="button" class="text" aria-expanded={all()} onClick={() => setAll(!all())}>{all() ? "Show fewer" : `Show all ${props.of.Groups.length} pipelines`}</button>
        </Show>
        <span>GitLab asked {ago(props.of.AskedS + props.tick)} ago<Show when={props.of.Capped}>, about the 100 most recently active projects only</Show></span>
      </p>
    </div>
  );
}

function Row(props: { g: WaitingGroup; tick: number; say?: string }) {
  const project = () => split(props.g.Project)[0];
  // A merge request pipeline whose title GitLab did not give has only a ref that says nothing to a person.
  const title = () => (props.g.Title && !props.g.Title.startsWith("refs/") ? props.g.Title : project());
  const href = () => (props.g.Known ? `/?open=${props.g.PipelineID}` : props.g.Link || undefined);
  const out = () => !props.g.Known && !!props.g.Link;
  return (
    <li>
      <a href={href()} target={out() ? "_blank" : undefined} rel={out() ? "noreferrer" : undefined} title={`${props.g.Project}, pipeline #${props.g.PipelineID}`}>
        <span>
          <b>{title()}</b>
          <small>{project()}{props.g.MR ? ` !${props.g.MR}` : ""}<Show when={props.g.By}> by {props.g.By}</Show> · {names(props.g.Jobs)}</small>
        </span>
        <Show when={props.say}><em>{props.say}</em></Show>
        <time title="Waiting this long">{dur(props.g.SinceS + props.tick)}</time>
      </a>
    </li>
  );
}
