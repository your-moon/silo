import { afterEach, beforeEach, expect, test } from "bun:test";
import { BURST, due, stream, watches } from "./stream";

class Fake extends EventTarget {
  readyState = 0;
  close() { this.readyState = 2; }
  say(name: string, data = "") {
    if (name === "open") this.readyState = 1;
    this.dispatchEvent(new MessageEvent(name, { data }));
  }
}

// A clock the tests move by hand.
const real = { setTimeout, clearTimeout };
let at = 0, ids = 0;
const timers = new Map<number, { at: number; f: () => void }>();
const pass = (ms: number) => {
  at += ms;
  for (const [id, t] of [...timers]) if (t.at <= at && timers.delete(id)) t.f();
};

const at3 = (gen: number, waiting = 0, gitlab = 0) => JSON.stringify({ gen, waiting, gitlab });

let made: Fake[] = [];
let hidden = false;
const line = () => stream(() => { const f = new Fake(); made.push(f); return f as never; }, () => hidden);

beforeEach(() => {
  made = [];
  hidden = false;
  timers.clear();
  Object.assign(globalThis, {
    setTimeout: (f: () => void, ms: number) => (timers.set(++ids, { at: at + ms, f }), ids),
    clearTimeout: (id: number) => void timers.delete(id),
  });
});
afterEach(() => void Object.assign(globalThis, real));

test("many listeners share one line, and a burst is one refresh for each", () => {
  const s = line();
  let a = 0, b = 0;
  s.on(() => a++);
  s.on(() => b++);
  expect(made.length).toBe(1);
  made[0]!.say("open");
  expect(s.up()).toBe(true);
  made[0]!.say("tick", at3(1));
  pass(BURST);
  expect(a).toBe(0); // where things stand is no news
  for (const n of [at3(2), at3(3), at3(4)]) made[0]!.say("update", n);
  expect(a).toBe(0);
  pass(BURST);
  expect([a, b]).toEqual([1, 1]);
});

test("a hidden page hangs up, and hears on its return what it missed", () => {
  const s = line();
  let n = 0;
  s.on(() => n++);
  made[0]!.say("open");
  made[0]!.say("tick", at3(1));
  hidden = true;
  s.sync();
  expect(made[0]!.readyState).toBe(2);
  expect(s.up()).toBe(false);
  hidden = false;
  s.sync();
  expect(made.length).toBe(2);
  made[0]!.say("update", at3(9)); // the old line says nothing any more
  made[1]!.say("open");
  made[1]!.say("tick", at3(2));
  pass(BURST);
  expect(n).toBe(1);
});

/** One listener per set of topics, and how often each was called since last asked. */
function listeners(s: ReturnType<typeof line>) {
  const n = { page: 0, hosts: 0, waiting: 0, both: 0 };
  s.on(() => n.page++);
  s.on(() => n.hosts++, ["gen"]);
  s.on(() => n.waiting++, ["waiting"]);
  s.on(() => n.both++, ["waiting", "gen"]);
  return () => {
    const { page, hosts, waiting, both } = n;
    n.page = n.hosts = n.waiting = n.both = 0;
    return [page, hosts, waiting, both];
  };
}

test("a listener hears of its own topics only", () => {
  const s = line();
  const heard = listeners(s);
  const say = (...a: [number, number, number]) => (made[0]!.say("update", at3(...a)), pass(BURST), heard());
  made[0]!.say("open");
  made[0]!.say("tick", at3(1, 1, 1));
  pass(BURST);
  expect(heard()).toEqual([0, 0, 0, 0]);
  expect(say(1, 2, 1)).toEqual([0, 0, 1, 1]); // the round about waiting jobs leaves the pages alone
  expect(say(2, 2, 1)).toEqual([1, 1, 0, 1]);
  expect(say(2, 2, 2)).toEqual([1, 0, 0, 0]);
  expect(say(2, 2, 2)).toEqual([0, 0, 0, 0]);
  expect(say(0, 2, 2)).toEqual([1, 1, 0, 1]); // the server started again and counts from 0
});

test("a burst gathers its topics, and the next one starts without them", () => {
  const s = line();
  const heard = listeners(s);
  made[0]!.say("tick", at3(1, 1, 1));
  made[0]!.say("update", at3(1, 2, 1));
  made[0]!.say("update", at3(1, 2, 2));
  pass(BURST);
  expect(heard()).toEqual([1, 0, 1, 1]);
  made[0]!.say("update", at3(1, 3, 2));
  pass(BURST);
  expect(heard()).toEqual([0, 0, 1, 1]);
});

test("a line that opens again tells which topics moved meanwhile", () => {
  const s = line();
  const heard = listeners(s);
  made[0]!.say("tick", at3(1, 1, 1));
  made[0]!.say("tick", at3(1, 5, 1));
  pass(BURST);
  expect(heard()).toEqual([0, 0, 1, 1]);
  // What a page did not hear before it was hidden it asks for itself when shown.
  made[0]!.say("update", at3(2, 5, 1));
  hidden = true;
  s.sync();
  hidden = false;
  s.sync();
  made[1]!.say("tick", at3(2, 6, 1));
  pass(BURST);
  expect(heard()).toEqual([0, 0, 1, 1]);
});

test("an event that cannot be read changes nothing", () => {
  const s = line();
  const heard = listeners(s);
  made[0]!.say("tick", at3(1));
  for (const bad of ["", "{", "7", "null"]) made[0]!.say("update", bad);
  pass(BURST);
  expect(heard()).toEqual([0, 0, 0, 0]);
  made[0]!.say("update", at3(2));
  pass(BURST);
  expect(heard()).toEqual([1, 1, 0, 1]);
});

test("no address listens to the waiting jobs unless its page asks for it", () => {
  for (const p of ["pipelines", "queue", "jobs", "insights", "caches", "hosts", "hosts/ci-1", "pipelines/7"]) expect(watches(`/api/v1/ui/${p}`)).toEqual(["gen", "gitlab"]);
  expect(watches("/api/v1/ui/nav")).toEqual(["gen"]);
});

test("a refusal is tried again later, a lost connection is left to the browser", () => {
  const s = line();
  s.on(() => {});
  made[0]!.say("open");
  made[0]!.readyState = 0;
  made[0]!.say("error");
  expect(s.up()).toBe(false);
  pass(60_000);
  expect(made.length).toBe(1);
  made[0]!.readyState = 2;
  made[0]!.say("error");
  s.sync(); // not before its time
  expect(made.length).toBe(1);
  pass(30_000);
  expect(made.length).toBe(2);
});

test("a browser without event streams asks by the clock", () => {
  const s = stream(undefined, () => false);
  s.on(() => {});
  expect(s.up()).toBe(false);
  expect(due(false, false, 0)).toBe(true);
  expect(due(true, false, 15_000)).toBe(false);
  expect(due(true, true, 15_000)).toBe(true);
  expect(due(true, false, 60_000)).toBe(true);
});
