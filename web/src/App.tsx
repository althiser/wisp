import { useEffect, type ReactNode } from "react";
import { Link, Route, Switch, useLocation } from "wouter";
import { WifiOff } from "lucide-react";
import { api, onUnauthenticated } from "./api/client";
import { setData, useQuery } from "./api/store";
import { useLiveEvents, useSystem } from "./api/queries";
import type { Session } from "./api/types";
import { LoadError, Spinner, cx } from "./components/ui";
import { Logo } from "./components/Logo";
import { PortNotice } from "./components/PortNotice";
import { Setup, Login } from "./pages/Auth";
import { Dashboard } from "./pages/Dashboard";
import { AddSite } from "./pages/AddSite";
import { DockerSites } from "./pages/DockerSites";
import { DockerReview } from "./pages/DockerReview";
import { IISSites } from "./pages/IISSites";
import { IISReview } from "./pages/IISReview";
import { ImportRedirect } from "./components/ImportParts";
import { SitePage } from "./pages/site/SitePage";
import { SettingsPage } from "./pages/Settings";
import { DatabaseBrowser } from "./pages/DatabaseBrowser";

export function App() {
  const session = useQuery<Session>("session", api.session);

  useEffect(
    () =>
      onUnauthenticated(() => {
        void session.reload();
      }),
    [session.reload],
  );

  if (!session.data) {
    if (session.error) {
      return (
        <Centered>
          <LoadError message="Can't reach NextServer. Check that the service is running." onRetry={() => void session.reload()} />
        </Centered>
      );
    }
    return (
      <Centered>
        <Spinner className="size-5 text-faint" />
      </Centered>
    );
  }

  const done = (s: Session) => setData("session", s);
  if (session.data.setupRequired) return <Setup onDone={done} />;
  if (!session.data.authenticated) return <Login onDone={done} />;
  return <SignedIn />;
}

function Centered({ children }: { children: ReactNode }) {
  return <div className="flex min-h-dvh items-center justify-center px-4">{children}</div>;
}

function SignedIn() {
  const down = useLiveEvents();
  const proxy = useSystem().data?.proxy;
  return (
    <div className="flex min-h-dvh flex-col">
      <TopBar />
      {proxy && !proxy.listening && <PortNotice proxy={proxy} />}
      {down && (
        <div role="status" className="border-b border-bad-line bg-bad-soft">
          <div className="mx-auto flex max-w-[1040px] items-center gap-2 px-4 py-2 text-sm font-medium text-bad sm:px-6">
            <WifiOff aria-hidden className="size-4" />
            Lost connection to NextServer. Reconnecting…
          </div>
        </div>
      )}
      <main className="mx-auto w-full max-w-[1040px] flex-1 px-4 pb-16 pt-6 sm:px-6 sm:pt-10">
        <Switch>
          <Route path="/" component={Dashboard} />
          <Route path="/sites/new" component={AddSite} />
          <Route path="/sites/new/docker" component={DockerSites} />
          <Route path="/sites/new/docker/:project">{(p) => <DockerReview project={p.project} />}</Route>
          <Route path="/sites/new/iis" component={IISSites} />
          <Route path="/sites/new/iis/:site">{(p) => <IISReview site={decodeURIComponent(p.site)} />}</Route>
          <Route path="/imports/:id">{(p) => <ImportRedirect id={p.id} />}</Route>
          <Route path="/sites/:name" nest>
            {(p) => <SitePage name={p.name} />}
          </Route>
          <Route path="/databases/:server/:database">
            {(p) => <DatabaseBrowser server={Number(p.server)} database={decodeURIComponent(p.database)} />}
          </Route>
          <Route path="/settings" component={SettingsPage} />
          <Route>
            <NotFound />
          </Route>
        </Switch>
      </main>
    </div>
  );
}

function TopBar() {
  const [loc] = useLocation();
  const item = (href: string, label: string, active: boolean) => (
    <Link
      href={href}
      aria-current={active ? "page" : undefined}
      className={cx(
        "rounded-control px-3 py-1.5 text-sm font-medium transition-colors",
        active ? "bg-subtle text-text" : "text-muted hover:text-text",
      )}
    >
      {label}
    </Link>
  );
  return (
    <header className="sticky top-0 z-20 border-b border-line bg-bg/85 backdrop-blur-md">
      <div className="mx-auto flex h-14 max-w-[1040px] items-center justify-between gap-4 px-4 sm:px-6">
        <Link href="/" className="flex items-center gap-2.5 rounded-control text-[15px] font-semibold text-text">
          <Logo className="size-6" />
          NextServer
        </Link>
        <nav aria-label="Main" className="flex items-center gap-1">
          {item("/", "Sites", loc === "/" || loc.startsWith("/sites") || loc.startsWith("/imports"))}
          {item("/settings", "Settings", loc.startsWith("/settings"))}
        </nav>
      </div>
    </header>
  );
}

function NotFound() {
  return (
    <div className="flex flex-col items-center gap-4 py-24 text-center">
      <h1 className="text-xl font-semibold">Page not found</h1>
      <Link href="/" className="text-sm font-medium text-accent-text hover:underline">
        Go to your sites
      </Link>
    </div>
  );
}
