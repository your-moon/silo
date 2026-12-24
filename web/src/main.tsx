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

const HOSTS = 12; // more than this and the sidebar points at the hosts page

const Icon = (props: { children: JSX.Element }) => (
  <svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.3" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">{props.children}</svg>
);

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
  const Item = (p: { href: string; text: string; children: JSX.Element }) => (
    <a href={p.href} aria-current={path() === p.href ? "page" : undefined}><Icon>{p.children}</Icon><span>{p.text}</span></a>
  );
  return (
    <div class="app">
      <div class="side">
        <a class="brand" href="/"><svg viewBox="0 0 18 18" aria-hidden="true"><path d="M3 5.6C3 3.6 5.7 2 9 2s6 1.6 6 3.6V16H3z" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round" /><path d="M3 9.5h12V16H3z" fill="currentColor" /></svg>Silo</a>
        <nav aria-label="Pages">
          <Item href="/" text="Pipelines"><path d="M2 4h6M5 8h7M9 12h5" /></Item>
          <Item href="/queue" text="Queue"><path d="M4.5 2h7M4.5 14h7M5 2c0 3.5 3 4 3 6s-3 2.500-3 6M11 2c0 3.500-3 4-3 6s3 2.500 3 6" /></Item>
          <Item href="/jobs" text="Job times"><circle cx="8" cy="8.500" r="5.500" /><path d="M8 8.500v-3M6.500 1.500h3" /></Item>
          <Item href="/caches" text="Caches"><path d="M8 2l6 3-6 3-6-3zM2 8l6 3 6-3M2 11l6 3 6-3" /></Item>
          <Item href="/hosts" text="Hosts"><rect x="2" y="2.500" width="12" height="4.500" rx="1.500" /><rect x="2" y="9" width="12" height="4.500" rx="1.500" /><path d="M4.750 4.750h.01M4.750 11.250h.01" stroke-width="1.8" /></Item>
        </nav>
        <Show when={nav.v?.Hosts?.length}>
          <nav class="hosts" aria-label="Hosts">
            <For each={nav.v!.Hosts!.slice(0, HOSTS)}>
              {(h) => (
                <a href={`/hosts/${encodeURIComponent(h.Name)}`} aria-current={host() === h.Name ? "page" : undefined}>
                  <i class="dot" data-tone={h.Tone} /><span>{h.Name}</span><Show when={h.Tone !== "ok"}><span class="vh">{h.Tone === "danger" ? "critical alert" : "has warnings"}</span></Show>
                </a>
              )}
            </For>
            <Show when={nav.v!.Hosts!.length > HOSTS}><a href="/hosts"><span>{nav.v!.Hosts!.length - HOSTS} more</span></a></Show>
          </nav>
        </Show>
        <p class="foot">Read only: cleanup runs on the hosts.<Show when={nav.v?.Version}><br />silo {nav.v!.Version}</Show></p>
      </div>
      <main>
        <Switch fallback={<div class="inner"><h1>Page not found</h1><p class="empty"><a href="/">Go to Pipelines</a></p></div>}>
          <Match when={path() === "/"}><Pipelines /></Match>
          <Match when={path() === "/queue"}><Queue /></Match>
          <Match when={path() === "/jobs"}><JobTimes /></Match>
          <Match when={path() === "/caches"}><Caches /></Match>
          <Match when={path() === "/hosts"}><Hosts /></Match>
          <Match when={host()} keyed>{(name) => <Host name={name} />}</Match>
        </Switch>
      </main>
    </div>
  );
}

render(() => <App />, document.getElementById("app")!);
