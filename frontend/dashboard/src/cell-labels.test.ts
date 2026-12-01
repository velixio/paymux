import { expect, test } from "vitest";
import { withCellLabels, type ViewNode } from "./adapter";

const el = (
  tag: string,
  attrs: Record<string, string> = {},
  ...children: ViewNode[]
): ViewNode => ({ tag, attrs, children });
const txt = (text: string): ViewNode => ({
  tag: "#text",
  attrs: {},
  children: [],
  text,
});
const labels = (row: ViewNode) =>
  row.children.map((c) => c.attrs["data-label"]);

test("every body cell is named after its column", () => {
  const t = el(
    "table",
    {},
    el(
      "thead",
      {},
      el(
        "tr",
        {},
        el("th", {}, txt(" Payment ")),
        el("th"),
        el("th", {}, el("span", {}, txt("Amount"))),
      ),
    ),
    el(
      "tbody",
      {},
      el(
        "tr",
        {},
        el("td", {}, txt("pay_1")),
        el("td", {}, el("button")),
        el("td", {}, txt("10.00 USD")),
      ),
      el("tr", {}, el("td", { colspan: "3" }, txt("No payments"))),
      el(
        "tr",
        {},
        el("td", { colspan: "2" }, txt("x")),
        el("td", { "data-label": "Own" }),
      ),
    ),
  );
  const body = withCellLabels(t).children[1];
  expect(labels(body.children[0])).toEqual(["Payment", undefined, "Amount"]);
  expect(labels(body.children[1])).toEqual([undefined]);
  expect(labels(body.children[2])).toEqual(["Payment", "Own"]);
  expect(
    t.children[1].children[0].children[0].attrs["data-label"],
  ).toBeUndefined();
});

test("a header spanning columns names each of them", () => {
  const t = el(
    "table",
    {},
    el(
      "thead",
      {},
      el(
        "tr",
        {},
        el("th", { colspan: "2" }, txt("Who")),
        el("th", {}, txt("When")),
      ),
    ),
    el("tbody", {}, el("tr", {}, el("td"), el("td"), el("td"))),
  );
  expect(labels(withCellLabels(t).children[1].children[0])).toEqual([
    "Who",
    "Who",
    "When",
  ]);
});

test("a table without a header, and a nested table, are left alone", () => {
  const inner = el(
    "table",
    {},
    el("tbody", {}, el("tr", {}, el("td"), el("td"))),
  );
  const t = el(
    "table",
    {},
    el(
      "thead",
      {},
      el("tr", {}, el("th", {}, txt("A")), el("th", {}, txt("B"))),
    ),
    el("tbody", {}, el("tr", {}, el("td", {}, inner), el("td"))),
  );
  const out = withCellLabels(t);
  expect(out.children[1].children[0].children[0].children[0]).toBe(inner);
  const bare = el("table", {}, el("tbody", {}, el("tr", {}, el("td"))));
  expect(withCellLabels(bare)).toBe(bare);
});
