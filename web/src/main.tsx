import { For, type JSX, Match, Show, Switch } from "solid-js";
import { render } from "solid-js/web";
import "../../internal/report/ui/style.css";
import "./app.css";
import { live } from "./api";
import Caches from "./pages/Caches";
import Host from "./pages/Host";
import Hosts from "./pages/Hosts";
import JobTimes from "./pages/JobTimes";
import Pipelines from "./pages/Pipelines";
import Queue from "./pages/Queue";
import { path } from "./router";
import type { Nav } from "./types";
import { Icon } from "./ui";

const LAMPS = 8; // more servers than this and only the ones in trouble get a lamp

function App() {
  const nav = live<Nav>(() => "/api/v1/ui/nav", "Name");
  const host = () => {
    const m = /^\/hosts\/([^/]+)$/.exec(path());
    try {
      return m ? decodeURIComponent(m[1]!) : "";
    } catch {
      return m![1]!;
    }
  };
  const lamps = () => {
    const all = nav.v?.Hosts ?? [];
    return all.length > LAMPS ? all.filter((h) => h.Tone !== "ok").slice(0, LAMPS) : all;
  };
  const Key = (p: { href: string; text: string; on?: boolean; children: JSX.Element }) => (
    <a class="key-cap" href={p.href} aria-current={path() === p.href || p.on ? "page" : undefined}><Icon>{p.children}</Icon><span>{p.text}</span></a>
  );
  return (
    <>
      <div class="deck-top">
        <a class="brand" href="/"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M5 7.500C5 5 8 3 12 3s7 2 7 4.500V21H5z" /><path d="M5 12h14M5 16.500h14" /></svg>silo</a>
        <nav aria-label="Pages">
          <Key href="/" text="Pipelines"><path d="M2 4h6M5 8h7M9 12h5" /></Key>
          <Key href="/queue" text="Queue"><path d="M4.500 2h7M4.500 14h7M5 2c0 3.500 3 4 3 6s-3 2.500-3 6M11 2c0 3.500-3 4-3 6s3 2.500 3 6" /></Key>
          <Key href="/hosts" text="Servers" on={!!host()}><rect x="2" y="2.500" width="12" height="4.500" rx="1.500" /><rect x="2" y="9" width="12" height="4.500" rx="1.500" /><path d="M4.750 4.750h.01M4.750 11.250h.01" stroke-width="1.8" /></Key>
          <Key href="/jobs" text="Job times"><circle cx="8" cy="8.500" r="5.500" /><path d="M8 8.500v-3M6.500 1.500h3" /></Key>
          <Key href="/caches" text="Caches"><path d="M8 2l6 3-6 3-6-3zM2 8l6 3 6-3M2 11l6 3 6-3" /></Key>
        </nav>
        <Show when={lamps().length}>
          <div class="lamps">
            <For each={lamps()}>
              {(h) => (
                <a href={`/hosts/${encodeURIComponent(h.Name)}`} aria-current={host() === h.Name ? "page" : undefined}>
                  <i data-tone={h.Tone} />{h.Name}<Show when={h.Tone !== "ok"}><span class="vh">{h.Tone === "danger" ? "critical alert" : "has warnings"}</span></Show>
                </a>
              )}
            </For>
          </div>
        </Show>
      </div>
      <main>
        <Switch fallback={<div class="inner"><h2>Page not found</h2><p class="empty"><a href="/">Go to Pipelines</a></p></div>}>
          <Match when={path() === "/"}><Pipelines /></Match>
          <Match when={path() === "/queue"}><Queue /></Match>
          <Match when={path() === "/jobs"}><JobTimes /></Match>
          <Match when={path() === "/caches"}><Caches /></Match>
          <Match when={path() === "/hosts"}><Hosts /></Match>
          <Match when={host()} keyed>{(name) => <Host name={name} />}</Match>
        </Switch>
      </main>
      <Show when={nav.v?.Version}><footer>silo {nav.v!.Version}</footer></Show>
    </>
  );
}

render(() => <App />, document.getElementById("app")!);
