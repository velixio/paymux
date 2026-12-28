import { describe, expect, test } from "vitest";
import { compactMoney, parseRevenue, scale } from "./revenue";
import { isDownloadPath } from "./adapter";
import { el, revenueTable } from "./revenue.test.helpers";

describe("parseRevenue", () => {
  test("parseRevenue reads data attributes", () => {
    const s = parseRevenue(
      revenueTable(
        [
          ["2026-10-01T00:00:00+05:30", 100000, 25000, 80000, 5000],
          ["2026-10-02T00:00:00+05:30", 0, 0, 0, 0],
        ],
        {
          "data-bucket": "month",
          "data-converted": "true",
          "data-estimated": "true",
        },
      ),
    )!;
    expect(s).toMatchObject({
      currency: "INR",
      exp: 2,
      bucket: "month",
      converted: true,
      estimated: true,
    });
    expect(s.points).toEqual([
      {
        start: "2026-10-01T00:00:00+05:30",
        gross: 100000,
        refunds: 25000,
        fees: 0,
        net: 75000,
        prevNet: 75000,
      },
      {
        start: "2026-10-02T00:00:00+05:30",
        gross: 0,
        refunds: 0,
        fees: 0,
        net: 0,
        prevNet: 0,
      },
    ]);
  });

  test("fees are taken off what is kept, in both periods", () => {
    const row = el("tr", {
      "data-start": "2026-10-01T00:00:00Z",
      "data-gross": "1000",
      "data-refunds": "200",
      "data-fees": "50",
      "data-prev-gross": "500",
      "data-prev-fees": "20",
    });
    const s = parseRevenue(el("table", { id: "revenue-data" }, [row]))!;
    expect(s.points[0]).toMatchObject({ fees: 50, net: 750, prevNet: 480 });
  });

  test("parseRevenue returns null without rows", () => {
    expect(parseRevenue(revenueTable([]))).toBeNull();
    expect(
      parseRevenue(el("table", { id: "revenue-data" }, [el("tr", {}, [])])),
    ).toBeNull();
  });

  test("parseRevenue tolerates missing or malformed numbers", () => {
    const s = parseRevenue(
      el("table", { id: "revenue-data" }, [
        el("tr", { "data-start": "2026-10-01T00:00:00Z", "data-gross": "x" }),
      ]),
    )!;
    expect(s.currency).toBe("");
    expect(s.exp).toBe(2);
    expect(s.points[0]).toMatchObject({
      gross: 0,
      refunds: 0,
      net: 0,
      prevNet: 0,
    });
  });
});

describe("scale", () => {
  test("scale handles all-zero series", () => {
    const s = scale([0, 0, 0], 200);
    expect(s.max).toBeGreaterThan(s.min);
    expect(Number.isNaN(s.y(0))).toBe(false);
    expect(s.ticks).toContain(0);
  });

  test("scale includes negative net", () => {
    const s = scale([-5000, 12000, 3000], 200);
    expect(s.min).toBeLessThan(0);
    expect(s.ticks).toContain(0);
    expect(s.y(s.max)).toBe(0);
    expect(s.y(s.min)).toBe(200);
    expect(s.y(0)).toBeGreaterThan(0);
    expect(s.y(0)).toBeLessThan(200);
  });

  test("scale picks nice ticks covering the data", () => {
    const s = scale([0, 4823100], 200);
    expect(s.ticks[0]).toBe(0);
    expect(s.ticks.at(-1)!).toBeGreaterThanOrEqual(4823100);
    const steps = new Set(s.ticks.slice(1).map((t, i) => t - s.ticks[i]));
    expect(steps.size).toBe(1);
    expect(s.ticks.length).toBeLessThanOrEqual(8);
  });
});

describe("compactMoney", () => {
  test.each([
    [95000, "INR", 2, "₹950"],
    [4823100, "INR", 2, "₹48.2K"],
    [48231000, "INR", 2, "₹4.8 L"],
    [1200000000, "INR", 2, "₹1.2 Cr"],
    [-4823100, "INR", 2, "-₹48.2K"],
    [0, "INR", 2, "₹0"],
    [123456789, "USD", 2, "$1.2M"],
    [950, "JPY", 0, "¥950"],
  ])("compactMoney %d %s", (minor, currency, exp, want) => {
    expect(compactMoney(minor, currency, exp)).toBe(want);
  });
});

test("the revenue CSV is a native download, not an in-app page", () => {
  expect(isDownloadPath("/dashboard/overview/revenue.csv")).toBe(true);
});
