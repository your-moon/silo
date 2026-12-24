import { expect, test } from "bun:test";
import { size } from "./format";
import { room, trouble } from "./load";
import { rows, trace } from "./timeline";
import type { Point, Server } from "./types";

const pt = (T: number, CPU: number, more: Partial<Point> = {}): Point => ({ T, CPU, IOWait: 0, Steal: 0, PCPU: 0, PMem: 0, PIO: 0, Load1: 0, Mem: 0, Jobs: 0, ...more });

test("a load line breaks where nothing was measured", () => {
  const t = trace([pt(0, 0), pt(60, 50), pt(600, 100), pt(660, 120)], (p) => p.CPU, (s) => s / 10, 200);
  expect(t.line).toBe("M0 100L60 50M600 0L660 0"); // and a share over 100% stays on the canvas
  expect(t.area.match(/Z/g)).toHaveLength(2);
});

test("one reading alone is still visible", () => {
  expect(trace([pt(60, 50)], (p) => p.CPU, (s) => s / 10, 200).line).toBe("M57 50L60 50");
});

test("each row of holders is a slot: no two of its jobs overlap", () => {
  const h = (From: number, To: number) => ({ From, To });
  const r = rows([h(0, 100), h(0, 40), h(41, 90), h(100, 120), h(95, 130)]);
  expect(r).toEqual([[h(0, 40), h(41, 90), h(95, 130)], [h(0, 100), h(100, 120)]]);
});

test("the server's trouble is named by what is short, and only when it is", () => {
  expect(trouble(pt(0, 99, { PCPU: 39, PIO: 39, Mem: 89 }))).toBe(""); // busy is not trouble
  expect(trouble(pt(0, 99, { PCPU: 78 }))).toContain("Short of CPU");
  expect(trouble(pt(0, 20, { PCPU: 41, PIO: 60 }))).toContain("disk");
  expect(trouble(pt(0, 99, { PCPU: 78, Mem: 95 }))).toContain("Memory");
});

test("room says whether the next job would wait", () => {
  const s = (Slots: number, n: number) => ({ Slots, Running: Array(n).fill({}) }) as Server;
  expect([room(s(2, 0)), room(s(2, 2)), room(s(1, 1)), room(s(8, 9)), room(s(0, 3))]).toEqual([
    "2 of 2 slots free", "Both slots are taken", "The only slot is taken", "All 8 slots are taken", "3 jobs running"]);
});

test("sizes read like the rest of Silo", () => {
  expect([size(0), size(310 * 2 ** 20), size(3.77 * 2 ** 30), size(119 * 2 ** 30)]).toEqual(["0 B", "310 MiB", "3.8 GiB", "119 GiB"]);
});
