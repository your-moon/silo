import { expect, test } from "bun:test";
import type { WaitingGroup, WaitingPage } from "./types";
import { byReason, headline, names, reason, shown, unknown } from "./waiting";

const group = (PipelineID: number, more: Partial<WaitingGroup> = {}): WaitingGroup => ({
  Key: `${PipelineID}`, Project: "acme/api", PipelineID, Title: "main", MR: 0, By: "", Link: "", Known: false, Stuck: false, Tags: ["docker"], Jobs: ["test"], SinceS: 60,
  Hosts: ["ci-1"], Free: false, Ahead: 0, ...more,
});
const page = (more: Partial<WaitingPage>): WaitingPage => ({ Known: true, On: true, Error: "", AskedS: 5, Waiting: 0, Stuck: 0, Partial: false, Capped: false, Limited: false, Others: 0, Groups: [], ...more });

test("the headline counts the list, stuck jobs apart", () => {
  expect(headline(page({ Waiting: 24, Stuck: 3 }))).toBe("24 jobs waiting, 3 will never start");
  expect(headline(page({ Waiting: 1 }))).toBe("1 job waiting");
  expect(headline(page({ Stuck: 1 }))).toBe("1 job will never start");
  expect(headline(page({ Waiting: 200, Partial: true }))).toBe("200+ jobs waiting");
  expect(headline(page({}))).toBe("");
  expect(headline(page({ Known: false, Waiting: 4 }))).toBe("");
});

test("each group says what it waits for", () => {
  expect(reason(group(1))).toBe("Waits for a free slot on ci-1. Next in line.");
  expect(reason(group(1, { Ahead: 3, Hosts: ["ci-1", "ci-2"] }))).toBe("Waits for a free slot on ci-1 or ci-2. 3 jobs queued before it.");
  expect(reason(group(1, { Free: true }))).toBe("ci-1 has a free slot, so it should start soon.");
  expect(reason(group(1, { Hosts: null, Tags: ["arm"] }))).toBe("Waits for a runner that takes jobs tagged arm. No server here has run one.");
});

test("stuck groups stand under why they never start", () => {
  const s = (id: number, Tags: string[] | null) => group(id, { Stuck: true, Tags });
  const by = byReason([s(1, ["light"]), s(2, null), s(3, ["light"])]);
  expect(by.map((g) => [g.say, g.of.length])).toEqual([
    ["No runner takes jobs tagged light. This will never start.", 2],
    ["No runner takes jobs without a tag. This will never start.", 1],
  ]);
});

test("eight show, and stuck ones do not push the others off", () => {
  const many = (n: number, Stuck: boolean) => Array.from({ length: n }, (_, i) => group(i + (Stuck ? 100 : 0), { Stuck }));
  const count = (stuck: number, line: number) => {
    const s = shown([...many(stuck, true), ...many(line, false)], false);
    return [s.stuck.length, s.line.length, s.more];
  };
  expect(count(20, 20)).toEqual([3, 5, 32]);
  expect(count(20, 1)).toEqual([7, 1, 13]);
  expect(count(1, 20)).toEqual([1, 7, 13]);
  expect(count(12, 0)).toEqual([8, 0, 4]);
  expect(count(2, 3)).toEqual([2, 3, 0]);
  expect(shown(many(12, false), true).line).toHaveLength(12);
});

test("job names are short", () => {
  expect(names(["lint"])).toBe("lint");
  expect(names(["test", "test", "lint", "build", "e2e", "e2e"])).toBe("test ×2, lint, build and 2 more");
});

test("missing names say why", () => {
  expect(unknown(page({}))).toBe("");
  expect(unknown(page({ Known: false, On: false }))).toContain("no GitLab token");
  expect(unknown(page({ Known: false, Limited: true }))).toContain("includes other teams' jobs");
  expect(unknown(page({ Known: false, Error: "GitLab answered 502" }))).toBe("Which jobs they are is not known: GitLab answered 502.");
});
