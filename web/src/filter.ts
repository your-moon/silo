import type { Alert, HostRow } from "./types";

/** The hosts of a group whose name contains q, whatever its case. An unknown group has none. */
export function pick(rows: HostRow[], alerts: Alert[], groups: Record<string, string[] | null>, group: string, q: string) {
  const text = q.trim().toLowerCase();
  const members = group ? new Set(groups[group] ?? []) : undefined;
  const shown = rows.filter((r) => (!members || members.has(r.Host)) && r.Host.toLowerCase().includes(text));
  const names = new Set(shown.map((r) => r.Host));
  return { rows: shown, alerts: alerts.filter((a) => names.has(a.Host)) };
}
