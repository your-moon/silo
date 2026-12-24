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

const day = new Intl.DateTimeFormat("en-GB", { weekday: "short", day: "numeric", month: "short" });
const hhmm = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit" });
export const time = (t: string | number | Date) => hhmm.format(new Date(t));

/** "Today", "Yesterday" or "Mon 21 Dec". */
export function dayName(t: string | number | Date, now = new Date()): string {
  const d = new Date(t);
  const days = Math.round((new Date(now).setHours(0, 0, 0, 0) - new Date(d).setHours(0, 0, 0, 0)) / 86400_000);
  return days === 0 ? "Today" : days === 1 ? "Yesterday" : day.format(d).replace(",", "");
}
/** A day's name in two parts, so a narrow place can show the first alone. */
export function dayParts(name: string): [string, string] {
  if (name === "Yesterday") return ["Yest", "erday"];
  const i = name.indexOf(" ");
  return i < 0 ? [name, ""] : [name.slice(0, i), name.slice(i)];
}
/** An hour on the clock: "Mon 21 Dec, 14:00". */
export const hourName = (t: string | number | Date) => `${dayName(t)}, ${time(t)}`;

/** "group/sub/app" as the part that names it and the part that says where it is. */
export function split(project: string): [name: string, group: string] {
  const i = project.lastIndexOf("/");
  return i < 0 ? [project, ""] : [project.slice(i + 1), project.slice(0, i)];
}

/** Bytes as the rest of Silo writes them: "3.8 GiB". */
export function size(b: number): string {
  const u = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  while (b >= 1024 && i < u.length - 1) (b /= 1024), i++;
  return `${b >= 100 || i < 2 ? Math.round(b) : b.toFixed(1)} ${u[i]}`;
}

/** "#12", nothing for another team's job: its id is made up. */
export const jobRef = (id: number) => (id > 0 ? `#${id}` : "");
