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

/** The end of an axis from zero: the next round number of seconds at or above max. */
export function niceMax(max: number): number {
  for (const s of [5, 10, 20, 30, 60, 120, 180, 300, 600, 900, 1200, 1800, 3600, 7200, 14400, 21600, 43200, 86400]) if (max <= s) return s;
  return Math.ceil(max / 86400) * 86400;
}
