import { act, renderHook } from "@testing-library/react";
import { QueryClient } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import {
  shouldRefreshDashboardHref,
  useDashboardLiveEvents,
} from "./live-events";

class FakeEventSource {
  static readonly CLOSED = 2;
  static current: FakeEventSource | undefined;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: ((event?: { data: string }) => void) | null = null;
  closed = false;
  readyState = 0;
  constructor(readonly url: string) {
    FakeEventSource.current = this;
  }
  close() {
    this.closed = true;
  }
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("EventSource", FakeEventSource);
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  FakeEventSource.current = undefined;
});

test("only operational dashboard pages are live", () => {
  expect(shouldRefreshDashboardHref("/dashboard/overview")).toBe(true);
  expect(shouldRefreshDashboardHref("/dashboard/analytics?range=7d")).toBe(
    true,
  );
  expect(shouldRefreshDashboardHref("/dashboard/payments/pay_1")).toBe(true);
  expect(shouldRefreshDashboardHref("/dashboard/settings")).toBe(false);
  expect(shouldRefreshDashboardHref("/docs")).toBe(false);
});

test("an SSE event invalidates clean operational tabs as one burst", async () => {
  const client = new QueryClient();
  for (const href of [
    "/dashboard/overview",
    "/dashboard/payments",
    "/dashboard/settings",
  ])
    client.setQueryData(["dashboard", href], { href });

  const { result, unmount } = renderHook(() =>
    useDashboardLiveEvents(client, new Set(["/dashboard/payments"])),
  );
  expect(FakeEventSource.current?.url).toBe("/dashboard/events");
  act(() => FakeEventSource.current?.onopen?.());
  expect(result.current).toBe("live");
  act(() => {
    FakeEventSource.current?.onmessage?.();
    FakeEventSource.current?.onmessage?.();
    vi.advanceTimersByTime(100);
  });
  await Promise.resolve();

  expect(
    client.getQueryState(["dashboard", "/dashboard/overview"])?.isInvalidated,
  ).toBe(true);
  expect(
    client.getQueryState(["dashboard", "/dashboard/payments"])?.isInvalidated,
  ).toBe(false);
  expect(
    client.getQueryState(["dashboard", "/dashboard/settings"])?.isInvalidated,
  ).toBe(false);
  unmount();
  expect(FakeEventSource.current?.closed).toBe(true);
});

test("reconnect refreshes data and a permanently closed stream stops retrying", () => {
  const client = new QueryClient();
  client.setQueryData(["dashboard", "/dashboard/overview"], {});
  const { result } = renderHook(() =>
    useDashboardLiveEvents(client, new Set()),
  );
  const source = FakeEventSource.current!;

  act(() => source.onerror?.());
  expect(result.current).toBe("connecting");
  act(() => {
    source.onopen?.();
    vi.advanceTimersByTime(100);
  });
  expect(result.current).toBe("live");
  expect(
    client.getQueryState(["dashboard", "/dashboard/overview"])?.isInvalidated,
  ).toBe(true);

  act(() => {
    source.readyState = FakeEventSource.CLOSED;
    source.onerror?.();
  });
  expect(result.current).toBe("unavailable");
});

test("a heartbeat refreshes at most once a minute, and not in a hidden window", () => {
  const client = new QueryClient();
  const refreshes = vi
    .spyOn(client, "invalidateQueries")
    .mockResolvedValue(undefined);
  renderHook(() => useDashboardLiveEvents(client, new Set()));
  const source = FakeEventSource.current!;
  const beat = () =>
    act(() => {
      vi.advanceTimersByTime(15_000);
      source.onmessage?.({ data: '{"type":"dashboard.sync"}' });
      vi.advanceTimersByTime(100);
    });
  act(() => source.onopen?.());
  beat();
  beat();
  beat();
  expect(refreshes).toHaveBeenCalledTimes(0);
  beat();
  expect(refreshes).toHaveBeenCalledTimes(1);

  // A real change is shown at once.
  act(() => {
    source.onmessage?.({ data: '{"type":"payment.succeeded"}' });
    vi.advanceTimersByTime(100);
  });
  expect(refreshes).toHaveBeenCalledTimes(2);

  const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
  for (let i = 0; i < 5; i++) beat();
  expect(refreshes).toHaveBeenCalledTimes(2);
  hidden.mockReturnValue(false);
  beat();
  expect(refreshes).toHaveBeenCalledTimes(3);
  hidden.mockRestore();
});

test("a window in the background gives its connection back and catches up when shown", () => {
  const client = new QueryClient();
  const refreshes = vi
    .spyOn(client, "invalidateQueries")
    .mockResolvedValue(undefined);
  const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(false);
  const show = (visible: boolean) => {
    hidden.mockReturnValue(!visible);
    document.dispatchEvent(new Event("visibilitychange"));
  };
  renderHook(() => useDashboardLiveEvents(client, new Set()));
  const first = FakeEventSource.current!;
  act(() => first.onopen?.());

  // A quick look at another window changes nothing.
  act(() => {
    show(false);
    vi.advanceTimersByTime(4_000);
    show(true);
    vi.advanceTimersByTime(10_000);
  });
  expect(first.closed).toBe(false);
  expect(FakeEventSource.current).toBe(first);

  act(() => {
    show(false);
    vi.advanceTimersByTime(5_000);
  });
  expect(first.closed).toBe(true);
  act(() => show(true));
  const second = FakeEventSource.current!;
  expect(second).not.toBe(first);
  act(() => {
    second.onopen?.();
    vi.advanceTimersByTime(100);
  });
  expect(refreshes).toHaveBeenCalledTimes(1);
  hidden.mockRestore();
});

test("a window opened in the background connects when it is first shown", () => {
  const hidden = vi.spyOn(document, "hidden", "get").mockReturnValue(true);
  renderHook(() => useDashboardLiveEvents(new QueryClient(), new Set()));
  expect(FakeEventSource.current).toBeUndefined();
  hidden.mockReturnValue(false);
  act(() => void document.dispatchEvent(new Event("visibilitychange")));
  expect(FakeEventSource.current).toBeDefined();
  hidden.mockRestore();
});
