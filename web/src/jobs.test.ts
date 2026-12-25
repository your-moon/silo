import { expect, test } from "bun:test";
import { has, pickJobs } from "./jobs";
import type { JobName } from "./types";

const job = (Name: string, more: Partial<JobName> = {}): JobName => ({
  Name, Jobs: 9, Passed: 9, Failed: 0, Flakes: 0, P50S: 60, P90S: 90, HasDur: true, Recent: 0, Earlier: 9, RecentP50S: 0, EarlierP50S: 60, Regression: false, Note: "", ...more,
});
const projects = [
  { Project: "acme/api", JobNames: [job("test", { Regression: true }), job("Lint"), job("e2e", { Flakes: 2, Failed: 2 })] },
  { Project: "acme/web", JobNames: [job("lint"), job("build", { Failed: 3 })] },
  { Project: "acme/docs", JobNames: null }, // GitLab was not asked
];
/** project: jobs, with a "+" when they are shown at once */
const found = (q: string, issues = false) =>
  Object.fromEntries([...pickJobs(projects, q, issues)].map(([p, f]) => [p, (f.open ? "+" : "") + f.jobs.map((j) => j.Name).join(" ")]));

test("without a filter every project is there and none is open", () => {
  const all = { "acme/api": "test Lint e2e", "acme/web": "lint build", "acme/docs": "" };
  expect(found("")).toEqual(all);
  expect(found("  ")).toEqual(all);
});

test("a project found by its name keeps its jobs and stays as it was", () => {
  expect(found("API")).toEqual({ "acme/api": "test Lint e2e" });
  expect(found("docs")).toEqual({ "acme/docs": "" });
});

test("a project found by a job opens on that job", () => {
  expect(found("lint")).toEqual({ "acme/api": "+Lint", "acme/web": "+lint" });
  expect(found("web lint")).toEqual({ "acme/web": "+lint" });
  expect(found("deploy")).toEqual({});
});

test("only slowed or flaky: a job that just failed is neither", () => {
  expect(found("", true)).toEqual({ "acme/api": "+test e2e" });
  expect(found("api", true)).toEqual({ "acme/api": "+test e2e" });
  expect(found("e2e", true)).toEqual({ "acme/api": "+e2e" });
  expect(found("lint", true)).toEqual({});
});

test("words are found in any order", () => {
  expect(has("acme/api lint", "LINT acme")).toBe(true);
  expect(has("acme/api lint", "lint web")).toBe(false);
  expect(has("acme/api", "")).toBe(true);
});
