import { plural } from "./format";
import type { Point, Server } from "./types";

/** From these shares on a figure is the reason things are slow and takes the colour of waiting. */
export const SHORT = 40; // % of the time some work stood still for want of CPU or disk
export const FULL = 90; // % of the memory in use

export const pct = (n: number) => `${Math.round(n)}%`;

/** What a job on this server runs into now, the worst first; "" when nothing is wrong. */
export function trouble(p: Point | null | undefined): string {
  if (!p) return "";
  if (p.Mem >= FULL) return `Memory is ${pct(p.Mem)} full.`;
  if (p.PIO >= SHORT && p.PIO >= p.PCPU) return `The disk is the bottleneck: work stood still for it ${pct(p.PIO)} of the time.`;
  if (p.PCPU >= SHORT) return `Short of CPU: work stood in line for a core ${pct(p.PCPU)} of the time.`;
  return "";
}

/** One line on whether the next job would wait. */
export function room(s: Server): string {
  const n = s.Running.length;
  if (!s.Slots) return n ? plural(n, "job") + " running" : "No job running";
  if (n >= s.Slots) return `${s.Slots === 1 ? "The only slot is" : s.Slots === 2 ? "Both slots are" : `All ${s.Slots} slots are`} taken`;
  return `${s.Slots - n} of ${s.Slots} slots free`;
}
