import { expect, test } from "bun:test";
import { figure, hours, once, share, trend } from "./insights";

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
