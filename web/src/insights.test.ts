import { afterAll, expect, test } from "bun:test";
import { createServer } from "vite";
import solid from "vite-plugin-solid";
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

// The two pages as the server's answers draw them. The answer comes from a stand-in for api.ts, so nothing is fetched.
const answer = globalThis as { page?: object };
const vite = await createServer({
  root: new URL("..", import.meta.url).pathname, configFile: false, logLevel: "error", appType: "custom", optimizeDeps: { noDiscovery: true }, define: { "location.origin": JSON.stringify("http://silo.test") },
  server: { middlewareMode: true, hmr: false, ws: false, watch: null },
  plugins: [
    { name: "answer", enforce: "pre", resolveId: (id) => (id === "../api" ? "\0api" : null),
      load: (id) => (id === "\0api" ? 'export const live = () => ({ v: globalThis.page, error: () => "", busy: () => false });' : null) },
    solid({ ssr: true }),
  ],
});
afterAll(() => vite.close());
const draw = async (page: "Caches" | "Insights", v: object) => {
  const web = await vite.ssrLoadModule("solid-js/web");
  const { default: of } = await vite.ssrLoadModule(`/src/pages/${page}.tsx`);
  answer.page = v;
  return (web.renderToString(() => web.createComponent(of, {})) as string).replace(/<!--.*?-->| data-hk="[^"]*"/g, "");
};
const text = (html: string) => html.replace(/<[^>]*>/g, " ").replace(/\s+/g, " ");

const go = { Proto: "go", Entries: "12", Size: "1.0 GiB", Hits: "90", Misses: "10", Rate: "90%", Puts: "12" };
const caches = { Hosts: null, Warm: null, WarmMore: "", Dups: null, Prewarm: null, DBs: null, BuildCache: [{ ...go, Rejected: "0" }] };

test("the build cache by project, open where it is short", async () => {
  const rows = [{ ...go, Project: "acme/api" }, { ...go, Project: "acme/api", Hits: "0", Rate: "0%", Branch: true }];
  const html = await draw("Caches", { ...caches, BuildCacheProjects: rows });
  expect(text(html)).toContain("By project (2)");
  expect(text(html)).toContain("acme/api go 12 1.0 GiB 90 10 90% 12");
  expect(text(html)).toContain("acme/api other branches go 12 1.0 GiB 0 10 no hit yet 12");
  expect(html.match(/badge good/g)).toHaveLength(2); // the protocol's own row, and the warm project
  const opens = (html: string) => /<details[^>]*\sopen[^>]*><summary>By project/.test(html);
  expect(opens(html)).toBe(true);
  const many = (n: number) => draw("Caches", { ...caches, BuildCacheProjects: Array(n).fill(rows[0]) });
  expect([opens(await many(10)), opens(await many(11))]).toEqual([true, false]);
});

test("a server that sends no projects shows none", async () => {
  for (const BuildCacheProjects of [undefined, null, []]) {
    const said = text(await draw("Caches", { ...caches, BuildCacheProjects }));
    expect(said).toContain("Hit rate");
    expect(said).not.toContain("By project");
  }
});

const copies = { Ranked: [{ Key: "copies", S: 7200, Bytes: 0, N: 3 }], Named: true,
  Copies: [{ Project: "acme/web", Link: "", Commits: 3, S: 7200, PushAndMR: true, ExamplePipelineID: 812 }] };
const auto = { Mode: "auto", Canceled: 12, WouldCancel: 0, SavedS: 5040 };

test("auto-cancel says what it saved", async () => {
  const said = text(await draw("Insights", { ...copies, AutoCancel: { ...auto, Recent: [{ When: "3m ago", Project: "acme/web", PipelineID: 812, Reason: "newer commit", DryRun: false }] } }));
  expect(said).toContain("auto Auto-cancel stopped 12 pipelines and saved 1.4h on the runners.");
  expect(said).toContain("acme/web #812 newer commit canceled 3m ago");
  expect(said.match(/Auto-cancel stopped/g)).toHaveLength(1);
});

test("auto-cancel that only watches does not claim to have canceled", async () => {
  const html = await draw("Insights", { ...copies, AutoCancel: { Mode: "observe", Canceled: 0, WouldCancel: 1, SavedS: 45, Recent: [{ When: "now", Project: "a", PipelineID: 1, Reason: "r", DryRun: true }] } });
  expect(html).toMatch(/data-tone="warning"[^>]*>observe/);
  expect(text(html)).toContain("It would have canceled 1 pipeline and saved 45s");
  expect(text(html)).toContain("would cancel now");
});

test("auto-cancel shows its error where no copies are left", async () => {
  const said = text(await draw("Insights", { Ranked: null, Named: true, AutoCancel: { ...auto, Canceled: 0, LastError: "the token lacks the api scope" } }));
  expect(said).toContain("has canceled no pipeline yet");
  expect(said).toContain("Auto-cancel failed last time: the token lacks the api scope");
});

test("a server without auto-cancel, or with it off, shows none", async () => {
  for (const AutoCancel of [undefined, null, { ...auto, Mode: "off" }, { ...auto, Mode: "" }]) {
    const said = text(await draw("Insights", { ...copies, AutoCancel }));
    expect(said).toContain("The same commit twice");
    expect(said).not.toContain("Auto-cancel");
  }
});
