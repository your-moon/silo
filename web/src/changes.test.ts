import { expect, test } from "bun:test";
import { named, started, track } from "./changes";
import { axis } from "./timeline";
import type { Change, Pipeline } from "./types";

const p = (v: Partial<Pipeline>) => ({ ID: 50, Project: "acme/shop/api", Source: "", Branch: "", Start: "2026-12-05T12:00:00Z", Segs: [], ...v }) as Pipeline;
const c = (v: Partial<Change>) => ({ Project: "acme/shop/api", Title: "", MR: null, Start: "2026-12-05T12:00:00Z", Pipelines: [p({})], ...v }) as Change;
const MR = { IID: 12, Link: "", Branch: "login-error" };

test("a push to another branch than the merge request's is its merge", () => {
  expect(started(p({ Source: "push", Branch: "main" }), c({ MR }))).toBe("merged to main");
  expect(started(p({ Source: "push", Branch: "login-error" }), c({ MR }))).toBe("push to login-error");
  expect(started(p({ Source: "push", Branch: "main" }), c({}))).toBe("push to main");
  expect(started(p({}), c({}))).toBe("");
});

test("without GitLab a change is named by its project and number", () => {
  expect(named(c({}))).toEqual({ title: "api", where: ["acme/shop", "#50"] });
  expect(named(c({ Title: "Login error on top", MR }))).toEqual({ title: "Login error on top", where: ["api", "!12", "login-error"] });
});

test("a pipeline that began later sits later on the clock of its change", () => {
  const { x } = axis([{ Kind: "run", S: 100 }]);
  const late = p({ Start: "2026-12-05T12:00:50Z", Segs: [{ Kind: "wait", S: 10 }, { Kind: "idle", S: 20 }, { Kind: "run", S: 20 }] });
  expect(track(late, c({}), x)).toEqual([{ kind: "wait", x: 50, w: 10 }, { kind: "run", x: 80, w: 20 }]);
});
