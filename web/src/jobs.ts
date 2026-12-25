import type { JobName, JobTimesPage } from "./types";

type Project = Pick<NonNullable<JobTimesPage["Projects"]>[number], "Project" | "JobNames">;
/** What is left of a project: the jobs to list, and whether they are the reason it is there and so are shown at once. */
export type Found = { jobs: JobName[]; open: boolean };

const words = (q: string) => q.toLowerCase().split(/\s+/).filter(Boolean);

/** Whether every word of q is in the text, whatever its case. */
export function has(text: string, q: string): boolean {
  const t = text.toLowerCase();
  return words(q).every((w) => t.includes(w));
}

/** Slower in the last 48 hours than before, or failed on a commit it passed on too. */
export const troubled = (j: Pick<JobName, "Regression" | "Flakes">) => j.Regression || j.Flakes > 0;

/**
 * The projects that match, by name. One found by its own name keeps all its jobs, one found by a job only the jobs that
 * match: "api lint" is the lint job of every project with api in its path. issues leaves only jobs in trouble.
 */
export function pickJobs(projects: readonly Project[], q: string, issues: boolean): Map<string, Found> {
  const ws = words(q);
  const out = new Map<string, Found>();
  for (const p of projects) {
    const all = p.JobNames ?? [];
    const named = has(p.Project, q);
    const hits = all.filter((j) => ws.some((w) => j.Name.toLowerCase().includes(w)) && has(`${p.Project} ${j.Name}`, q));
    const jobs = (named ? all : hits).filter((j) => !issues || troubled(j));
    if (jobs.length || (named && !issues)) out.set(p.Project, { jobs, open: issues || hits.length > 0 });
  }
  return out;
}
