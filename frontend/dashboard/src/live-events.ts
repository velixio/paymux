import { useEffect, useRef, useState } from "react";
import type { QueryClient } from "@tanstack/react-query";

export type LiveConnection = "connecting" | "live" | "unavailable";

const LIVE_SECTIONS = new Set([
  "overview",
  "analytics",
  "fees",
  "payments",
  "subscriptions",
  "invoices",
  "disputes",
  "reconciliation",
  "reports",
  "alerts",
]);

/**
 * The server's heartbeat covers what has no event of its own (alerts,
 * reconciliation runs). It comes every 15 s; refresh for it about once a minute.
 */
const HEARTBEAT_REFRESH_MS = 55_000;

/**
 * A window in the background gives its connection back after this long. Over
 * plain HTTP a browser allows six connections per address, so six windows
 * holding a stream would leave none to load anything with.
 */
const HIDDEN_CLOSE_MS = 5_000;

function isHeartbeat(event?: MessageEvent<string>): boolean {
  try {
    return JSON.parse(event?.data ?? "null")?.type === "dashboard.sync";
  } catch {
    return false;
  }
}

/** Reports whether a cached dashboard page contains operational live data. */
export function shouldRefreshDashboardHref(href: string): boolean {
  const path = new URL(href, "http://localhost").pathname;
  if (!path.startsWith("/dashboard/")) return false;
  return LIVE_SECTIONS.has(path.split("/")[2] || "");
}

/**
 * Opens one authenticated SSE stream for the workspace and coalesces bursts
 * into one refresh of every clean operational tab.
 */
export function useDashboardLiveEvents(
  client: QueryClient,
  dirtyHrefs: ReadonlySet<string>,
): LiveConnection {
  const [connection, setConnection] = useState<LiveConnection>("connecting");
  const dirtyHrefsRef = useRef(dirtyHrefs);
  dirtyHrefsRef.current = dirtyHrefs;

  useEffect(() => {
    if (typeof EventSource === "undefined") {
      setConnection("unavailable");
      return;
    }
    let source: EventSource | undefined;
    let closing: ReturnType<typeof setTimeout> | undefined;
    let refresh: ReturnType<typeof setTimeout> | undefined;
    let dropped = false;
    let refreshedAt = Date.now();
    const schedule = () => {
      if (refresh !== undefined) return;
      refresh = setTimeout(() => {
        refresh = undefined;
        refreshedAt = Date.now();
        void client.invalidateQueries({
          predicate: (query) => {
            const href = query.queryKey[1];
            return (
              typeof href === "string" &&
              !dirtyHrefsRef.current.has(href) &&
              shouldRefreshDashboardHref(href)
            );
          },
        });
      }, 100);
    };
    const open = () => {
      const opened = new EventSource("/dashboard/events");
      source = opened;
      opened.onopen = () => {
        setConnection("live");
        if (dropped) schedule();
        dropped = false;
      };
      opened.onerror = () => {
        dropped = true;
        setConnection(
          opened.readyState === EventSource.CLOSED
            ? "unavailable"
            : "connecting",
        );
      };
      opened.onmessage = (event) => {
        if (
          isHeartbeat(event) &&
          (document.hidden || Date.now() - refreshedAt < HEARTBEAT_REFRESH_MS)
        )
          return;
        schedule();
      };
    };
    const onVisibility = () => {
      clearTimeout(closing);
      if (!document.hidden) {
        // Back in view: catch up on what happened meanwhile.
        if (!source) open();
        return;
      }
      closing = setTimeout(() => {
        source?.close();
        source = undefined;
        dropped = true;
      }, HIDDEN_CLOSE_MS);
    };
    if (!document.hidden) open();
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      clearTimeout(closing);
      clearTimeout(refresh);
      source?.close();
    };
  }, [client]);
  return connection;
}
