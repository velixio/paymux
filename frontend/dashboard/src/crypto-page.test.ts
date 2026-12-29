import { readFileSync } from "node:fs";
import { afterEach, beforeEach, expect, test, vi } from "vitest";

// The buyer's crypto page (web/static/js/crypto.js), as the hub serves it.
const script = readFileSync("../web/static/js/crypto.js", "utf8");
const page = (state: string | null, text: string) =>
  `<main>${state ? `<div data-crypto-state="${state}" hidden></div>` : ""}<p>${text}</p><select><option>A</option><option>B</option></select></main>`;
let answer: () => unknown;

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal(
    "fetch",
    vi.fn(async () => answer()),
  );
  document.body.innerHTML = page("pending addr 0", "Send");
  new Function(script)();
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});
const html = (body: string) => () => ({ ok: true, text: async () => body });
const wait = () => vi.advanceTimersByTimeAsync(10_000);

test("nothing is touched until the payment's state changes, then polling ends with it", async () => {
  const main = document.querySelector("main")!;
  main.querySelector("select")!.value = "B";
  answer = html(page("pending addr 0", "Send"));
  await wait();
  expect(document.querySelector("main")).toBe(main);
  expect(main.querySelector("select")!.value).toBe("B");

  answer = () => Promise.reject(new Error("offline"));
  await wait();
  expect(document.querySelector("main")).toBe(main);

  answer = html(page("confirming addr 1", "Seen"));
  await wait();
  expect(document.body.textContent).toContain("Seen");

  answer = html(page(null, "Expired"));
  await wait();
  expect(document.body.textContent).toContain("Expired");
  await wait();
  expect(fetch).toHaveBeenCalledTimes(4);
});

test("a paid payment follows the server's redirect", async () => {
  const reload = vi.spyOn(location, "reload").mockImplementation(() => {});
  answer = () => ({ type: "opaqueredirect", ok: false });
  await wait();
  expect(reload).toHaveBeenCalledTimes(1);
  await wait();
  expect(fetch).toHaveBeenCalledTimes(1);
});
