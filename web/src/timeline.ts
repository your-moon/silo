import type { Seg } from "./types";

/** A stretch with nothing asked of a runner, drawn shorter than it was. */
export type Gap = { x: number; w: number; s: number };

export type Axis = {
  /** Seconds from the pipeline's start to percent of the width. */
  x: (s: number) => number;
  gaps: Gap[];
  ticks: { x: number; label: number }[];
};

const GAP = 0.06; // the share of the active time a longer idle stretch is cut to
const STEPS = [1, 2, 5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600, 7200, 14400, 28800, 86400];

/**
 * Lays a pipeline's stretches on one axis. A deploy started by hand two days later would squeeze the jobs before it
 * into a pixel, so idle stretches are cut to a fixed share and marked as gaps.
 */
export function axis(segs: Seg[]): Axis {
  const active = segs.reduce((a, g) => a + (g.Kind === "idle" ? 0 : g.S), 0);
  const cap = Math.max(active * GAP, 1e-3);
  const parts: { from: number; s: number; at: number; w: number }[] = [];
  let from = 0;
  let at = 0;
  for (const g of segs) {
    const w = g.Kind === "idle" ? Math.min(g.S, cap) : g.S;
    parts.push({ from, s: g.S, at, w });
    from += g.S;
    at += w;
  }
  const width = at || 1;
  const x = (s: number) => {
    let p = parts[0];
    if (!p) return 0;
    for (const q of parts) if (q.from <= s) p = q;
    const inside = p.s > 0 ? Math.min(1, Math.max(0, (s - p.from) / p.s)) : 0;
    return (100 * (p.at + inside * p.w)) / width;
  };
  const gaps = parts.filter((p) => p.w < p.s).map((p) => ({ x: (100 * p.at) / width, w: (100 * p.w) / width, s: p.s }));

  // Ticks count from the start, so they stop where the axis stops being to scale.
  const cut = parts.find((p) => p.w < p.s);
  const scaled = cut ? cut.from : from;
  const step = STEPS.find((s) => width / s <= 6) ?? 86400 * Math.ceil(width / 86400 / 6);
  const ticks = [];
  for (let s = 0; s <= scaled + 1e-6; s += step) {
    if (x(s) <= 94) ticks.push({ x: x(s), label: s });
  }
  return { x, gaps, ticks };
}

/** How strong a square of the queue's week is, 0.06 to 1: a wait of 10 s is hardly one, half an hour is as bad as it gets. */
export function heat(s: number): number {
  return s < 5 ? 0.06 : Math.min(1, 0.16 + 0.84 * (Math.log(Math.max(10, s) / 10) / Math.log(180)));
}

/** A line and the area under it, on a 1000 by 100 canvas. v is 0 to 100. */
export type Trace = { line: string; area: string };

/**
 * Draws a series between two unix times. Where the server sent nothing for longer than gap seconds the line breaks:
 * a straight line across would claim a load nobody measured.
 */
export function trace<T extends { T: number }>(points: readonly T[], v: (p: T) => number, x: (t: number) => number, gap: number): Trace {
  const runs: [number, number][][] = [];
  let last = -Infinity;
  for (const p of points) {
    if (p.T - last > gap) runs.push([]);
    runs.at(-1)!.push([Math.round(x(p.T) * 100) / 10, Math.round(1000 - 10 * Math.min(100, Math.max(0, v(p)))) / 10]);
    last = p.T;
  }
  let line = "";
  let area = "";
  for (const r of runs) {
    // One reading alone is a short dash, or it would not be seen at all.
    const at = r.length > 1 ? r : [[r[0]![0] - 3, r[0]![1]] as [number, number], r[0]!];
    const path = at.map(([a, b], i) => `${i ? "L" : "M"}${a} ${b}`).join("");
    line += path;
    area += `${path}L${at.at(-1)![0]} 100L${at[0]![0]} 100Z`;
  }
  return { line, area };
}

/** Puts jobs that held slots into rows so that no two in a row overlap: each row is a slot. */
export function rows<T extends { From: number; To: number }>(held: readonly T[], slack = 1): T[][] {
  const out: T[][] = [];
  for (const h of [...held].sort((a, b) => a.From - b.From || a.To - b.To)) {
    const row = out.find((r) => r.at(-1)!.To <= h.From + slack);
    if (row) row.push(h);
    else out.push([h]);
  }
  return out;
}
