/** Seconds as people say them: "8s", "2m 5s", "1h 3m", "2d 4h". Two units at most, and no zero second unit. */
export function dur(s: number): string {
  const n = Math.round(s);
  if (n < 60) return `${n}s`;
  const [big, small, a, b] =
    n < 3600 ? [60, 1, "m", "s"] as const : n < 86400 ? [3600, 60, "h", "m"] as const : [86400, 3600, "d", "h"] as const;
  const rest = Math.floor((n % big) / small);
  return `${Math.floor(n / big)}${a}${rest ? ` ${rest}${b}` : ""}`;
}

/** How long ago, in one unit: "<1m", "12m", "3h", "2d". */
export function ago(sec: number): string {
  if (sec < 60) return "<1m";
  if (sec < 3600) return `${Math.floor(sec / 60)}m`;
  if (sec < 48 * 3600) return `${Math.floor(sec / 3600)}h`;
  return `${Math.floor(sec / 86400)}d`;
}

export const num = (n: number) => n.toLocaleString("en-US");
export const plural = (n: number, one: string, many = `${one}s`) => `${num(n)} ${n === 1 ? one : many}`;

const clock = new Intl.DateTimeFormat("en-GB", { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
export const when = (t: string | number | Date) => clock.format(new Date(t));
