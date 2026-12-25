import { expect, test } from "bun:test";
import { figure, hours, lanesYAML, once, onceYAML, opens, share, trend, warmth } from "./insights";

test("time lost is in hours once there is one", () => {
  expect([45, 2700, 3600, 5040, 35_800, 36_000, 4_334_400].map(hours)).toEqual(["45s", "45m", "1.0h", "1.4h", "9.9h", "10h", "1,204h"]);
});

test("a rate that rounds to none is not none", () => {
  expect([0, 0.001, 0.056, 1].map(share)).toEqual(["0%", "<1%", "6%", "100%"]);
});

test("the trend of a job, once enough runs say so", () => {
  const j = (EarlierP50S: number, RecentP50S: number, Earlier = 5, Recent = 3) => trend({ EarlierP50S, RecentP50S, Earlier, Recent });
  expect(j(60, 100)).toBe("1.7x as long");
  expect(j(100, 125)).toBe("25% slower");
  expect(j(100, 60)).toBe("40% faster");
  expect(j(100, 105)).toBe("steady");
  expect(j(2, 5)).toBe("steady"); // three seconds are nothing
  expect(j(60, 100, 4)).toBe("-");
  expect(j(60, 100, 5, 2)).toBe("-");
  expect(j(0, 30)).toBe("30.0x as long");
});

test("a figure counts what is behind it", () => {
  expect(figure({ Key: "queue", S: 7200, Bytes: 0, N: 1 })).toEqual(["Waiting for a runner", "2.0h", "1 job"]);
  expect(figure({ Key: "unowned", S: 0, Bytes: 3 * 2 ** 30, N: 2 })).toEqual(["Disk nobody owns", "3.0 GiB", "2 items"]);
});

test("what to change depends on what started the copy", () => {
  expect(once({ PushAndMR: true })).toContain("merge request");
  expect(once({ PushAndMR: false })).toContain("interruptible: true");
});

/** The snippet without its comments. */
const code = (yaml: string) => yaml.split("\n").filter((l) => !l.trim().startsWith("#"));

test("the fix for short jobs tags the jobs of one project", () => {
  const lanes = [
    { Project: "acme/api", Job: "lint" }, { Project: "acme/web", Job: "types" }, { Project: "acme/api", Job: "check:deps" },
    { Project: "acme/api", Job: "unit 1/3" }, { Project: "acme/api", Job: "unit 2/3" }, { Project: "acme/api", Job: "scan: [amd64, slim]" },
  ];
  const text = lanesYAML("acme/api", lanes);
  expect(text).toStartWith("# .gitlab-ci.yml of acme/api\n");
  // A parallel job is one job in the file, whatever GitLab calls its runs.
  expect(code(text)).toEqual(["lint", "check:deps", "unit", "scan"].flatMap((j) => [`${j}:`, "  tags: [light]"]));
});

test("a job name that YAML would read as something else is in quotes", () => {
  const key = (Job: string) => code(lanesYAML("a", [{ Project: "a", Job }]))[0];
  expect(["it's fine", "build #2", "on", "404", "a: b", "- x", "ends:", "\u{1f680} ship"].map(key)).toEqual(
    ["'it''s fine':", "'build #2':", "'on':", "'404':", "'a: b':", "'- x':", "'ends:':", "'\u{1f680} ship':"]);
  expect(key("a\nb")).toBe('"a\\nb":');
});

test("the fix for a commit that ran twice depends on what started the copy", () => {
  expect(code(onceYAML({ PushAndMR: true })).slice(0, -1)).toEqual([
    "workflow:", "  rules:", '    - if: $CI_PIPELINE_SOURCE == "push" && $CI_OPEN_MERGE_REQUESTS', "      when: never", "    - when: always", "default:",
  ]);
  const other = onceYAML({ PushAndMR: false });
  expect(other).not.toContain("workflow");
  for (const text of [onceYAML({ PushAndMR: true }), other]) expect(text).toMatch(/\ndefault:\n  interruptible: true/);
});

test("a pipeline of another team has no address", () => {
  expect([opens(812), opens(0), opens(-3)]).toEqual(["/?open=812", "", ""]);
});

test("a build cache is warm once most lookups hit", () => {
  const of = (Hits: string, Misses: string) => warmth({ Hits, Misses });
  expect([of("0", "0"), of("0", "900"), of("1", "1"), of("2", "1"), of("10", "90")]).toEqual(["cold", "cold", "", "warm", ""]);
});
