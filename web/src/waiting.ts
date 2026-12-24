import { num, plural } from "./format";
import type { WaitingGroup, WaitingPage } from "./types";

const SHOWN = 8; // groups listed before "show all"
const STUCK = 3; // of them kept for what never starts, when others wait too

/** The headline over the list: it counts the jobs the list holds. "" when nothing waits or GitLab was not heard. */
export function headline(w: WaitingPage | undefined): string {
  if (!w?.Known || !(w.Waiting || w.Stuck)) return "";
  const more = w.Partial ? "+" : "";
  if (!w.Waiting) return `${num(w.Stuck)}${more} ${w.Stuck === 1 ? "job" : "jobs"} will never start`;
  return `${num(w.Waiting)}${more} ${w.Waiting === 1 ? "job" : "jobs"} waiting${w.Stuck ? `, ${num(w.Stuck)} will never start` : ""}`;
}

const either = (of: string[]) => (of.length < 3 ? of.join(" or ") : `${of.slice(0, -1).join(", ")} or ${of.at(-1)}`);
const tagged = (tags: string[] | null) => (tags?.length ? `tagged ${tags.join(" and ")}` : "without a tag");

/** Why stuck jobs never start. */
export const never = (tags: string[] | null) => `No runner takes jobs ${tagged(tags)}. This will never start.`;

/** What a group that can start waits for. */
export function reason(g: WaitingGroup): string {
  const hosts = g.Hosts ?? [];
  if (!hosts.length) return `Waits for a runner that takes jobs ${tagged(g.Tags)}. No server here has run one.`;
  const ahead = g.Ahead ? `${plural(g.Ahead, "job")} queued before it.` : "Next in line.";
  if (g.Free) return `${either(hosts)} has a free slot, so it should start soon.${g.Ahead ? ` ${ahead}` : ""}`;
  return `Waits for a free slot on ${either(hosts)}. ${ahead}`;
}

/** Which groups show before "show all": the stuck ones lead but do not push all the others off. */
export function shown(groups: WaitingGroup[], all: boolean): { stuck: WaitingGroup[]; line: WaitingGroup[]; more: number } {
  const stuck = groups.filter((g) => g.Stuck);
  const line = groups.filter((g) => !g.Stuck);
  if (all) return { stuck, line, more: 0 };
  const s = Math.min(stuck.length, Math.max(STUCK, SHOWN - line.length));
  const out = { stuck: stuck.slice(0, s), line: line.slice(0, SHOWN - s) };
  return { ...out, more: groups.length - out.stuck.length - out.line.length };
}

/** Stuck groups under the sentence that says why, one per set of tags. */
export function byReason(stuck: WaitingGroup[]): { say: string; of: WaitingGroup[] }[] {
  const out: { say: string; of: WaitingGroup[] }[] = [];
  for (const g of stuck) {
    const say = never(g.Tags);
    const at = out.find((o) => o.say === say);
    if (at) at.of.push(g);
    else out.push({ say, of: [g] });
  }
  return out;
}

/** "lint, test and 3 more": the names of a group, each once. */
export function names(jobs: string[]): string {
  const all = new Map<string, number>();
  for (const j of jobs) all.set(j, (all.get(j) ?? 0) + 1);
  const each = [...all].map(([j, n]) => (n > 1 ? `${j} ×${n}` : j));
  const more = [...all.values()].slice(3).reduce((a, n) => a + n, 0);
  return each.slice(0, 3).join(", ") + (more ? ` and ${more} more` : "");
}

/** Why the names are missing, "" when they are not. */
export function unknown(w: WaitingPage | undefined): string {
  if (!w || w.Known) return "";
  return why(w) + (w.Limited ? " The count includes other teams' jobs." : "");
}

function why(w: WaitingPage): string {
  if (!w.On) return "Which jobs they are is not known: Silo has no GitLab token.";
  return `Which jobs they are is not known: ${w.Error || "GitLab has not answered yet"}.`;
}
