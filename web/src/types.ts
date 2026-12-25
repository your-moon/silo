// The shapes of /api/v1/ui/*. Field names are Go's; see internal/report and internal/ci. A Go nil slice arrives as null.
type List<T> = T[] | null;

export type Fresh = { ReadS: number; Late: List<{ Host: string; S: number }> };
export type Tone = "ok" | "warning" | "danger";
export type Nav = { Hosts: List<{ Name: string; Tone: Tone }>; Version: string; Limited: boolean };

export type Seg = { Kind: "run" | "wait" | "idle"; S: number };
export type Job = {
  ID: number; Link: string; Runner: string; Host: string; Name: string; Stage: string; Failed: boolean; Allowed: boolean; Canceled: boolean; Running: boolean;
  FailureReason: string; Q: number; S: number; E: number; WaitS: number; RunS: number; WaitKnown: boolean; QueueSize: number;
};
export type Status = "passed" | "warned" | "failed" | "canceled" | "manual" | "queued" | "running";
export type Pipeline = {
  ID: number; Link: string; Project: string; Status: Status; Running: boolean; WaitKnown: boolean; Source: string; Branch: string; SHA: string; By: string; Next: { Name: string; Tags: List<string> } | null; Start: string; End: string;
  ActiveS: number; RunS: number; WaitS: number; IdleS: number; Segs: List<Seg>; Why: string; WaitedFor: string; Jobs: List<Job>;
};
export type Twice = { SHA: string; Pipelines: number[]; Jobs: string[]; S: number };
/** A merge request with all its pipelines, or a commit without one. Its times are those of all of them on one clock. */
export type Change = {
  Key: string; Project: string; Title: string; MR: { IID: number; Link: string; Branch: string } | null; Status: Status; WaitKnown: boolean; Running: boolean;
  Start: string; End: string; ActiveS: number; RunS: number; WaitS: number; Segs: List<Seg>; Why: string; WaitedFor: string; Twice: List<Twice>; Pipelines: Pipeline[];
};
export type PipelinesPage = {
  Changes: Change[]; Matching: number; Total: number; Pipelines: number; GitLab: { On: boolean; Error: string; Left: number };
  Projects: List<{ Name: string; Pipelines: number }>; AnyWait: boolean; Fresh: Fresh; From: string; Hours: List<Hour>;
};
/** What all jobs together did in one hour. */
export type Hour = { WaitS: number; RunS: number; Jobs: number };

export type RunnerQueue = {
  Runner: string; Host: string; Jobs: number; Known: number; P50S: number; P90S: number; TotalS: number; Peak: number; Slots: number; Limit: number;
  Hours: { Jobs: number; P90S: number }[];
};
export type ProjectQueue = {
  Project: string; Jobs: number; Known: number; P50S: number; P90S: number; TotalS: number; Runner: string; Host: string;
};
export type QueuePage = { Runners: List<RunnerQueue>; Projects: List<ProjectQueue>; From: string; AnyWait: boolean; Jobs: number; Fresh: Fresh };

export type RunnerLine = {
  Runner: string; Host: string; Jobs: number; Failed: number; P50S: number; P90S: number; HasDur: boolean; Left: number; Width: number; Slow: boolean;
};
/** One job of a project by its GitLab name. Typical times are of runs that passed. */
export type JobName = {
  Name: string; Jobs: number; Passed: number; Failed: number; Flakes: number; P50S: number; P90S: number; HasDur: boolean;
  Recent: number; Earlier: number; RecentP50S: number; EarlierP50S: number; Regression: boolean; Note: string;
};
export type JobTimesPage = {
  Any: boolean;
  Slowed: List<{ Project: string; Link: string; Job: string; Note: string; By: number }>; SlowedMore: number;
  Projects: List<{ Project: string; Link: string; Jobs: number; Failed: number; Pools: List<{ Heading: string; Lines: List<RunnerLine> }>; JobNames: List<JobName>; NamesMore: number; Evicted: List<string> }>;
  ProjMore: string;
  Slow: List<{ Project: string; Link: string; Note: string }>;
  HostLines: List<{ Host: string; Jobs: string; Evictions: string; Shared: string; Note: string; Bad: boolean }>;
  Runners: List<{ Runner: string; Name: string; Host: string; Jobs: string; Last: string }>;
  Skipped: List<{ Project: string; Hits: number; Misses: number; Minutes: string; Last: string }>;
};

/** One kind of waste: S for what costs time, Bytes for what costs disk, N of what. */
export type Waste = { Key: "queue" | "flaky" | "copies" | "cache" | "unowned"; S: number; Bytes: number; N: number };
export type Copied = { Project: string; Link: string; Commits: number; S: number; PushAndMR: boolean; ExamplePipelineID: number };
export type InsightsPage = {
  Ranked: List<Waste>; Named: boolean;
  Worst: { Runner: string; Host: string; TotalS: number; P90S: number; Jobs: number } | null;
  Lanes: List<{ Project: string; Link: string; Job: string; Runner: string; Host: string; Runs: number; P50S: number; P90S: number; WaitP50S: number; WaitP90S: number; WaitS: number }>;
  LanesMore: number;
  Flaky: List<{ Project: string; Link: string; Job: string; Flakes: number; Runs: number; FlakeRate: number; WastedS: number; ExamplePipelineID: number }>;
  FlakyMore: number;
  Copies: List<Copied>; CopiesMore: number;
  Evicted: List<{ Host: string; Evictions: number; Bytes: number }>;
  Cold: List<{ Project: string; Link: string; Host: string; Kind: string }>; ColdMore: number;
  Copied: number; CopyBytes: number;
  Unowned: List<{ Host: string; Kind: string; Name: string; Size: number }>; UnownedMore: number; OwnersYAML: string;
  AutoCancel?: AutoCancelView | null;
};
/** What the server did about pipelines that ran twice. Observe only counts what it would have canceled. Older servers send none. */
export type AutoCancelView = {
  Mode: string; Canceled: number; WouldCancel: number; SavedS: number; LastError?: string;
  Recent?: List<{ When: string; Project: string; PipelineID: number; Reason: string; DryRun: boolean }>;
};

export type Alert = { Host: string; Level: string; Tone: Tone; Message: string };
export type Meter = { Used: number; Keep: number; Below: boolean; Label: string };
export type Chart = {
  Line: string; Area: string; LimitY: number; HasLimit: boolean; EndPct: number; Below: boolean; Top: string; Base: string; From: string; Mid: string; Label: string;
};
export type HostRow = {
  Host: string; Crit: number; Warn: number; Mount: string; UsedPct: number; Stale: boolean; Cleanup: string; CleanupFailed: boolean;
  Version: string; Drift: boolean; Flags: List<string>; FreeKeep: string; Days: string; Age: string; Hot: boolean; Meter: Meter; Spark: Chart | null;
};
export type HostsPage = {
  Rows: List<HostRow>; Alerts: List<Alert>; Figures: List<{ Label: string; Value: string; Note: string }>; Missing: List<string>; Notice: string;
  Services: List<{ Name: string; Kind: string; Host: string; Where: string; Size: string; Rate: string; UsedBy: string }>;
  Failures: List<{ Webhook: string; Event: string; Key: string; Error: string; When: string; Pending: number }>;
  Groups: Record<string, string[] | null> | null;
};

export type Item = {
  Name: string; Kind: string; Owner: string; Size: string; Age: string; Prev: string; Week: string; Cost: string; Why: string; Link: string;
  SizeNote: string; AgeNote: string; Share: number;
};
export type Disk = {
  Mount: string; FS: string; Used: string; Size: string; Free: string; Pct: number; Delta: string; Rate24h: string; Rate7d: string; DaysFull: string;
  Keeps: string; Evicted: string; Below: boolean; Meter: Meter; Chart: Chart | null; Top: List<Item>;
};
export type HostPage = {
  Host: string; When: string; Age: string; Stale: boolean; Disks: List<Disk>;
  Owners: List<{ Owner: string; Link: string; Total: string; Max: string; Over: string; Rate: string; Flag: boolean; HasMax: boolean; Share: number }>;
  OwnersMore: string; Alerts: List<Alert>; Growers: List<Item>; Orphans: List<Item>;
  Plans: List<{ Mount: string; Need: string; Reclaim: string; Pct: number; Projected: number; Keeps: string; Over: boolean; Reachable: boolean; Gap: string; Picked: List<Item>; Protected: number; ProtectedSize: string }>;
  BudgetPlans: List<{ Owner: string; Total: string; Max: string; Need: string; Reclaim: string; Gap: string; Reachable: boolean; Picked: List<Item> }>;
  Warns: List<string>; NoHistory: boolean; Partial: boolean; HasCheck: boolean; CheckText: string; CheckBad: boolean; HasCleanup: boolean;
  CleanupWhen: string; CleanupSummary: string; CleanupFailed: boolean; CleanupActions: List<string>; Hardware: string; HasAgent: boolean;
  Version: string; ConfigSrc: string; ConfigSHA: string; Mode: string; Auth: string; Notes: List<string>;
};

export type CachesPage = {
  Hosts: List<string>;
  Warm: List<{ Project: string; Link: string; Cells: { Kept: string; Note: string; Jobs: number }[]; Cold: string }>;
  WarmMore: string;
  Dups: List<{ Identity: string; Kind: string; Total: string; Hosts: List<string>; Shared: string }>;
  Prewarm: List<{ Host: string; Image: string; State: string; When: string; Bad: boolean }>;
  DBs: List<{
    Host: string; Engine: string; RAM: string; Rate: string; Note: string; Bad: boolean;
    Templates: List<{ Name: string; Project: string; Size: string; Built: string; Last: string; Leases: string; Build: string }>;
    Leases: List<{ Name: string; Project: string; Holder: string; Size: string; Left: string }>;
    Projects: List<{ Project: string; Hits: string; Builds: string; HitMS: string; BuildMS: string }>;
  }>;
  BuildCache: List<{ Proto: string; Entries: string; Size: string; Hits: string; Misses: string; Rate: string; Puts: string; Rejected: string }>;
  BuildCacheProjects?: List<BuildCacheProjectRow>;
};
/** One protocol of one project. Branch: of its other branches and merge requests, which are kept apart. Older servers send none. */
export type BuildCacheProjectRow = {
  Project: string; Proto: string; Entries: string; Size: string; Hits: string; Misses: string; Rate: string; Puts: string; Branch?: boolean;
};

/** One point of a server's load. All but T, Load1 and Jobs are percentages. */
export type Point = { T: number; CPU: number; IOWait: number; Steal: number; PCPU: number; PMem: number; PIO: number; Load1: number; Mem: number; Jobs: number };
export type Holder = {
  ID: number; PipelineID: number; Name: string; Link: string; Project: string; Runner: string; Status: string; HeldS: number; From: number; To: number; Same: boolean;
};
export type Wait = {
  JobID: number; Host: string; S: number; Slots: number; Limit: number; FullS: number; LimitS: number; FreeS: number; Ahead: number; Later: number;
  Why: string; Holders: List<Holder>; More: number; MoreS: number;
};
export type Ran = Point & { JobID: number; Known: number };
export type PipelineDetail = {
  ID: number; Waits: Wait[]; Ran: Ran[]; Servers: { Host: string; Cores: number; MemB: number; Since: string | null; Points: List<Point> }[];
  Ahead: Neighbour[]; Behind: Neighbour[];
};
/** Another pipeline in the same line. S is how long it was ahead, or waited behind. */
export type Neighbour = { PipelineID: number; Project: string; Title: string; By: string; MR: number; Jobs: number; S: number };
/** A job of the last hour, for the picture of the slots. From and To are unix seconds; a running one ends now. */
export type Recent = { ID: number; PipelineID: number; Name: string; Project: string; Failed: boolean; Canceled: boolean; From: number; To: number; WaitS: number; Running: boolean };
export type RunningJob = { ID: number; PipelineID: number; Name: string; Link: string; Project: string; Runner: string; RunS: number; WaitS: number };
export type Server = {
  Host: string; Pulse: boolean; Fresh: boolean; AgeS: number; Cores: number; CPUModel: string; MemB: number; SwapB: number; OS: string; Kernel: string; UpS: number;
  Now: Point | null; Mem: number; Procs: List<{ name: string; n: number; cores: number; mem: number }>; Slots: number; Running: RunningJob[]; Recent: Recent[];
  Limits: List<{ Name: string; Limit: number; Busy: number }>; Waiting: number; TakenS: number; LastEndS: number; Jobs24: number; Failed24: number; WaitS24: number;
  Disks: List<{ Mount: string; Used: number; Size: number; Free: number; Pct: number }>; Points: List<Point>; Since: string | null; Notes: List<string>;
};
export type ServersPage = { Servers: Server[]; Hours: number; From: string; To: string };
/** The jobs of one pipeline that wait for the same reason. */
export type WaitingGroup = {
  Key: string; Project: string; PipelineID: number; Title: string; MR: number; By: string; Link: string; Known: boolean; Stuck: boolean;
  Tags: List<string>; Jobs: string[]; SinceS: number; Hosts: List<string>; Free: boolean; Ahead: number;
};
export type WaitingPage = {
  Known: boolean; On: boolean; Error: string; AskedS: number; Waiting: number; Stuck: number; Partial: boolean; Capped: boolean; Limited: boolean; Others: number; Groups: WaitingGroup[];
};
