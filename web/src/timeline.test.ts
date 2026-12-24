import { expect, test } from "bun:test";
import { ago, dur } from "./format";
import { pick } from "./filter";
import { axis, niceMax } from "./timeline";
import type { Alert, HostRow, Seg } from "./types";

const seg = (Kind: Seg["Kind"], S: number): Seg => ({ Kind, S });

test("a pipeline without idle time is drawn to scale", () => {
  const a = axis([seg("wait", 60), seg("run", 180)]);
  expect(a.x(0)).toBe(0);
  expect(a.x(60)).toBeCloseTo(25);
  expect(a.x(240)).toBeCloseTo(100);
  expect(a.gaps).toEqual([]);
  expect(a.ticks.map((t) => t.label)).toEqual([0, 60, 120, 180]);
});

test("a deploy two days later does not squeeze the jobs before it", () => {
  const day2 = 2 * 86400;
  const a = axis([seg("run", 100), seg("idle", day2), seg("run", 100)]);
  expect(a.gaps).toHaveLength(1);
  expect(a.gaps[0]!.s).toBe(day2);
  expect(a.gaps[0]!.w).toBeCloseTo((100 * 12) / 212); // cut to 6% of the 200 active seconds
  expect(a.x(100)).toBeCloseTo((100 * 100) / 212);
  expect(a.x(100 + day2)).toBeCloseTo((100 * 112) / 212);
  expect(a.x(200 + day2)).toBeCloseTo(100);
  expect(Math.max(...a.ticks.map((t) => t.label))).toBeLessThanOrEqual(100); // no tick past the cut
});

test("a short idle stretch keeps its size", () => {
  expect(axis([seg("run", 100), seg("idle", 3), seg("run", 100)]).gaps).toEqual([]);
});

test("nothing to draw is not a crash", () => {
  const a = axis([]);
  expect(a.x(5)).toBe(0);
  expect(a.gaps).toEqual([]);
});

test("durations", () => {
  expect([0, 8.4, 59.6, 60, 125, 3600, 3780, 86400, 100000].map(dur)).toEqual(["0s", "8s", "1m", "1m", "2m 5s", "1h", "1h 3m", "1d", "1d 3h"]);
  expect([5, 700, 7200, 200000].map(ago)).toEqual(["<1m", "11m", "2h", "2d"]);
  expect([0.5, 61, 100000].map(niceMax)).toEqual([5, 120, 172800]);
});

test("the host filter combines group and name, and takes the alerts along", () => {
  const rows = ["ci-1", "ci-2", "edge-1"].map((Host) => ({ Host }) as HostRow);
  const alerts = rows.map((r) => ({ Host: r.Host }) as Alert);
  const groups = { ci: ["ci-1", "ci-2"] };
  const names = (group: string, q: string) => pick(rows, alerts, groups, group, q).rows.map((r) => r.Host);
  expect(names("", "")).toHaveLength(3);
  expect(names("ci", "2")).toEqual(["ci-2"]);
  expect(names("", "EDGE")).toEqual(["edge-1"]);
  expect(names("nope", "")).toEqual([]);
  expect(pick(rows, alerts, groups, "", "edge").alerts.map((a) => a.Host)).toEqual(["edge-1"]);
});
