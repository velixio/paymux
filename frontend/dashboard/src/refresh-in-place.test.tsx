import { afterEach, beforeEach, expect, test, vi } from "vitest";
import {
  act,
  cleanup,
  fireEvent,
  screen,
  waitFor,
} from "@testing-library/react";
import {
  api,
  calls,
  handlers,
  mount,
  pageHtml,
  resetHost,
} from "./host.test.helpers";

// A background refresh must never disturb what the person is doing: the page
// is updated in place, and not touched at all when nothing changed.
const PATH = "/dashboard/payments";
const row = (id: string, status: string) =>
  `<tr><td><a href="/dashboard/payments/${id}">${id}</a></td><td>${status}</td></tr>`;
const list = (...rows: string[]) =>
  pageHtml(
    "Payments",
    `<details><summary>More</summary><p>Extra</p></details>
<form action="/dashboard/x" method="post"><input type="hidden" name="csrf" value="t"><input name="n" value="a" aria-label="n"></form>
<table><thead><tr><th>Payment</th><th>Note</th></tr></thead><tbody>${rows.join("")}</tbody></table>`,
  );
const reload = async (n: number) => {
  act(() => api.reload(api.state.activeId));
  await waitFor(() => expect(calls[PATH]).toBe(n));
  await act(async () => {
    await new Promise((r) => setTimeout(r, 20));
  });
};
const rowOf = (id: string) =>
  screen.getByRole("link", { name: id }).closest("tr")!;

beforeEach(resetHost);
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

test("a refresh with the same data does not touch the page", async () => {
  handlers[PATH] = () => list(row("pay_1", "one"));
  await mount(PATH);
  await screen.findByText("pay_1");
  const section = document.querySelector("section.react-content")!;
  const changes: MutationRecord[] = [];
  const watch = new MutationObserver((records) => changes.push(...records));
  watch.observe(section, {
    childList: true,
    subtree: true,
    characterData: true,
    attributes: true,
  });
  await reload(2);
  watch.disconnect();
  expect(
    changes.map((c) => `${c.type} ${c.target.nodeName} ${c.attributeName}`),
  ).toEqual([]);
});

test("a refresh with new data keeps rows, focus and opened details", async () => {
  handlers[PATH] = (n) =>
    n === 1
      ? list(row("pay_1", "one"))
      : list(row("pay_2", "new"), row("pay_1", "changed"));
  await mount(PATH);
  await screen.findByText("pay_1");
  const before = rowOf("pay_1");
  const details = document.querySelector("details")!;
  details.open = true;
  const input = screen.getByLabelText("n");
  input.focus();
  await reload(2);
  expect(await screen.findByText("changed")).toBeTruthy();
  // The new payment is on top and the old row is still the same element, so a
  // selection or keyboard position in it stays on its own payment.
  expect(rowOf("pay_1")).toBe(before);
  expect(before.previousElementSibling).toBe(rowOf("pay_2"));
  expect(document.querySelector("details")).toBe(details);
  expect(details.open).toBe(true);
  expect(document.activeElement).toBe(input);
});

test("typing while a refresh is on its way keeps what was typed", async () => {
  handlers[PATH] = (n) => list(row("pay_1", n === 1 ? "one" : "changed"));
  await mount(PATH);
  await screen.findByText("pay_1");
  act(() => api.reload(api.state.activeId));
  fireEvent.input(screen.getByLabelText("n"), { target: { value: "typed" } });
  await screen.findByText("changed");
  expect((screen.getByLabelText("n") as HTMLInputElement).value).toBe("typed");
  expect(api.dirtyIds.size).toBe(1);
});

test("an untouched field takes the refreshed value and is not an edit", async () => {
  handlers[PATH] = (n) =>
    list(row("pay_1", `v${n}`)).replace(
      'name="n" value="a"',
      `name="n" value="${n === 1 ? "a" : "b"}"`,
    );
  await mount(PATH);
  await screen.findByText("v1");
  await reload(2);
  const input = screen.getByLabelText("n") as HTMLInputElement;
  expect(input.value).toBe("b");
  fireEvent.input(input, { target: { value: "c" } });
  await waitFor(() => expect(api.dirtyIds.size).toBe(1));
  fireEvent.input(input, { target: { value: "b" } });
  await waitFor(() => expect(api.dirtyIds.size).toBe(0));
});

test("a saved form starts fresh, and a later refresh leaves it in place", async () => {
  handlers["/dashboard/x"] = () => list(row("pay_1", "saved"));
  handlers[PATH] = () => list(row("pay_1", "one"));
  await mount(PATH);
  await screen.findByText("pay_1");
  const input = screen.getByLabelText("n");
  fireEvent.input(input, { target: { value: "typed" } });
  await waitFor(() => expect(api.dirtyIds.size).toBe(1));
  fireEvent.submit(input.closest("form")!);
  await screen.findByText("saved");
  await waitFor(() => expect(api.dirtyIds.size).toBe(0));
  const after = screen.getByLabelText("n");
  expect(after).not.toBe(input);
  await reload(2);
  await screen.findByText("one");
  expect(screen.getByLabelText("n")).toBe(after);
});
