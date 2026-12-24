import { split } from "./format";
import type { Change, Pipeline } from "./types";

/** What started a pipeline, in the words of whoever pushed. Empty without GitLab. */
export function started(p: Pipeline, c: Pick<Change, "MR">): string {
  if (p.Source === "merge_request_event") return "merge request";
  if (p.Source === "push") return c.MR && p.Branch !== c.MR.Branch ? `merged to ${p.Branch}` : `push to ${p.Branch}`;
  if (p.Source === "schedule") return `scheduled on ${p.Branch}`;
  if (p.Source === "web") return "started by hand";
  if (p.Source === "parent_pipeline" || p.Source === "pipeline") return "started by another pipeline";
  return p.Source ? p.Source.replace(/_/g, " ") : "";
}

/** The line that names a change, and the one below it that says where it is. */
export function named(c: Change): { title: string; where: string[] } {
  const [name, group] = split(c.Project);
  const last = c.Pipelines.at(-1)!;
  if (!c.Title) return { title: name, where: [group, `#${last.ID}`].filter(Boolean) };
  const branch = c.MR?.Branch || last.Branch;
  return { title: c.Title, where: [name, c.MR ? `!${c.MR.IID}` : last.Source === "schedule" ? "scheduled" : "", branch].filter(Boolean) };
}

/** A pipeline's stretches placed on the clock of its change, in percent. */
export function track(p: Pipeline, c: Pick<Change, "Start">, x: (s: number) => number) {
  let at = (Date.parse(p.Start) - Date.parse(c.Start)) / 1000;
  const out: { kind: string; x: number; w: number }[] = [];
  for (const g of p.Segs ?? []) {
    const a = x(at);
    at += g.S;
    if (g.Kind !== "idle") out.push({ kind: g.Kind, x: a, w: x(at) - a });
  }
  return out;
}
