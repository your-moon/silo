import { afterEach, beforeEach, expect, test } from "bun:test";
import { BURST, due, stream } from "./stream";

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
  made[0]!.say("tick", "1");
  pass(BURST);
  expect(a).toBe(0); // where things stand is no news
  for (const n of ["2", "3", "4"]) made[0]!.say("update", n);
  expect(a).toBe(0);
  pass(BURST);
  expect([a, b]).toEqual([1, 1]);
});

test("a hidden page hangs up, and hears on its return what it missed", () => {
  const s = line();
  let n = 0;
  s.on(() => n++);
  made[0]!.say("open");
  made[0]!.say("tick", "1");
  hidden = true;
  s.sync();
  expect(made[0]!.readyState).toBe(2);
  expect(s.up()).toBe(false);
  hidden = false;
  s.sync();
  expect(made.length).toBe(2);
  made[0]!.say("update", "9"); // the old line says nothing any more
  made[1]!.say("open");
  made[1]!.say("tick", "2");
  pass(BURST);
  expect(n).toBe(1);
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
