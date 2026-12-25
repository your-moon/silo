import { dur, num, plural, size } from "./format";
import type { Copied, JobName, Waste } from "./types";

/** Time lost, in hours once there is one, so that a day and a half and forty hours can be compared: "45m", "1.4h", "1,204h". */
export function hours(s: number): string {
  if (s < 3600) return dur(s);
  const h = s / 3600;
  return `${h < 9.95 ? h.toFixed(1) : num(Math.round(h))}h`;
}

/** A share as a percentage, "<1%" for one that rounds to none. */
export function share(x: number): string {
  const p = Math.round(100 * x);
  return x > 0 && p === 0 ? "<1%" : `${p}%`;
}

/** The last two days of a job against the days before, "-" with too few runs on either side to say. */
export function trend(j: Pick<JobName, "Recent" | "Earlier" | "RecentP50S" | "EarlierP50S">): string {
  if (j.Recent < 3 || j.Earlier < 5) return "-"; // as many as the server wants before it calls a job slower
  const diff = j.RecentP50S - j.EarlierP50S;
  const by = j.RecentP50S / Math.max(j.EarlierP50S, 1);
  if (Math.abs(diff) < 5 || Math.abs(by - 1) < 0.1) return "steady";
  if (by >= 1.5) return `${by.toFixed(1)}x as long`;
  return `${Math.round(100 * Math.abs(by - 1))}% ${diff > 0 ? "slower" : "faster"}`;
}

/** One kind of waste as a figure: what, how much, of what. */
export function figure(w: Waste): [label: string, value: string, note: string] {
  switch (w.Key) {
    case "queue":
      return ["Waiting for a runner", hours(w.S), plural(w.N, "job")];
    case "flaky":
      return ["Flaky jobs", hours(w.S), plural(w.N, "failure") + " for nothing"];
    case "copies":
      return ["The same commit twice", hours(w.S), plural(w.N, "commit")];
    case "cache":
      return ["Cache cleared", size(w.Bytes), plural(w.N, "eviction")];
    case "unowned":
      return ["Disk nobody owns", size(w.Bytes), plural(w.N, "item")];
  }
}

/** What to change so that a commit runs once. */
export const once = (c: Pick<Copied, "PushAndMR">) =>
  c.PushAndMR
    ? "A push and its merge request each start a pipeline. Keep one with workflow: rules."
    : "Something else starts a second pipeline. Keep one with workflow: rules, and set interruptible: true so that auto-cancel can stop an outdated one.";

/** The address that opens a pipeline with its jobs and the load of its servers, "" for another team's, whose id is made up. */
export const opens = (pipeline: number) => (pipeline > 0 ? `/?open=${pipeline}` : "");

/** A job as .gitlab-ci.yml has it: GitLab adds "1/3" or ": [a, b]" to the runs of a parallel one. */
const written = (job: string) => job.replace(/(?: \d+\/\d+|: \[.*\])$/, "");

/** A string as a YAML key, in quotes only when YAML would read something else without them. */
function yamlKey(s: string): string {
  if (/\p{C}/u.test(s)) return JSON.stringify(s);
  const plain = /^[a-z_][\w./:-]*$/i.test(s) && !s.endsWith(":") && !/^(?:true|false|null|yes|no|on|off|y|n)$/i.test(s);
  return plain ? s : `'${s.replaceAll("'", "''")}'`;
}

/** Tags that move the short jobs of one project to a runner of their own. */
export function lanesYAML(project: string, lanes: { Project: string; Job: string }[]): string {
  const jobs = new Set(lanes.filter((l) => l.Project === project).map((l) => written(l.Job)));
  return [
    `# .gitlab-ci.yml of ${project}`,
    "# Add the tags to the jobs that are there: a second job of the same name would replace the first.",
    ...[...jobs].map((j) => `${yamlKey(j)}:\n  tags: [light]`),
  ].join("\n");
}

/** What keeps a commit from running twice, as far as .gitlab-ci.yml can. */
export function onceYAML(c: Pick<Copied, "PushAndMR">): string {
  const rules = [
    "workflow:",
    "  rules:",
    "    # With a merge request open, its own pipeline runs and the one of the push does not.",
    '    - if: $CI_PIPELINE_SOURCE == "push" && $CI_OPEN_MERGE_REQUESTS',
    "      when: never",
    "    - when: always",
  ];
  return [
    `# Top level of .gitlab-ci.yml. Add to ${c.PushAndMR ? "workflow and default" : "default"} if the file has ${c.PushAndMR ? "them" : "it"}.`,
    ...(c.PushAndMR ? rules : []),
    "default:",
    "  interruptible: true # a newer commit stops this pipeline; set false on jobs that deploy",
  ].join("\n");
}

/** How well a build cache does: no hit yet, most lookups were hits, or neither. */
export function warmth(b: { Hits: string; Misses: string }): "cold" | "warm" | "" {
  const hits = Number(b.Hits);
  if (!hits) return "cold";
  return hits > Number(b.Misses) ? "warm" : "";
}
