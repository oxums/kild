// What loads arrives from the top down. It may never take away what somebody already sees or types into, and never
// keep a page blank because a request does not end.
import { afterEach, expect, it, vi } from "vitest";
import { inOrder } from "./in-order";

const WAIT = '<i class="k-skeleton"></i>';
let el: HTMLElement;
let stop: (() => void) | undefined;

const draw = (html: string, from?: string) => {
  el = document.body.appendChild(document.createElement("div"));
  el.innerHTML = html;
  stop = inOrder(el, from ? () => document.getElementById(from) : undefined);
};
const get = (id: string) => document.getElementById(id)!;
const unseen = () => [...el.querySelectorAll("[id]")].filter((e) => e.closest("[data-k-waits]")).map((e) => e.id);
/** The observer is told after the script, before anything is painted. */
const told = async () => {
  for (let i = 0; i < 3; i++) await Promise.resolve();
};
const arrives = (id: string) => {
  get(id).querySelector(".k-skeleton")!.replaceWith("here");
  return told();
};

afterEach(() => {
  stop?.();
  el.remove();
  vi.useRealTimers();
});

it("keeps what follows a placeholder unseen until it is there, and hides nothing that was seen", async () => {
  draw(`<section id="a">${WAIT}</section><section id="b">B</section><section id="c">C</section>`);
  expect(unseen()).toEqual(["b", "c"]);
  stop!(); // React's strict mode calls a ref twice
  expect(unseen()).toEqual([]);
  stop = inOrder(el);
  await arrives("a");
  expect(unseen()).toEqual([]);

  // It loads again while one card moves and another one is new.
  get("a").insertAdjacentHTML("beforeend", WAIT);
  el.append(get("b"));
  el.insertAdjacentHTML("beforeend", '<section id="new">New</section>');
  await told();
  expect(unseen()).toEqual(["new"]);
  await arrives("a");
  expect(unseen()).toEqual([]);
});

it("waits no longer than it may, however many requests never end", async () => {
  vi.useFakeTimers();
  draw(`<section id="a">${WAIT}</section><section id="b">B</section>`);
  vi.advanceTimersByTime(2000);
  get("a").insertAdjacentHTML("beforeend", WAIT);
  await told();
  expect(unseen()).toEqual(["b"]);
  vi.advanceTimersByTime(500);
  expect(unseen()).toEqual([]);
  get("b").insertAdjacentHTML("afterend", '<p id="c">C</p>'); // and nothing waits for the same ones again
  await told();
  expect(unseen()).toEqual([]);
});

it("does not hide a field that has the keyboard", async () => {
  draw(`<section id="a">${WAIT}</section><section id="b">B</section>`);
  get("a").insertAdjacentHTML("afterend", '<form id="add"><input id="name"></form>');
  get("name").focus(); // autoFocus: in the same commit
  await told();
  expect(unseen()).toEqual(["b"]);
});

it("leaves the place a link led to where it is, and the cards above it that were seen", async () => {
  draw(`<section id="a">A ${WAIT}</section><section id="b">B</section><section id="place">Here</section><section id="c">${WAIT}</section><section id="d">D</section>`, "place");
  expect(unseen()).toEqual(["a", "d"]);
  await arrives("a");
  expect(unseen()).toEqual(["d"]);
  get("a").insertAdjacentHTML("beforeend", WAIT);
  await told();
  expect(unseen()).toEqual(["d"]);
});

it("shows what a click opens at once, and keeps the order in a tab that a click opened", async () => {
  draw(`<section id="a">${WAIT}</section><div id="tab">Before</div>`);
  await arrives("a");
  get("a").insertAdjacentHTML("beforeend", WAIT); // it loads again, and nothing waits
  await told();
  get("a").insertAdjacentHTML("afterend", '<p id="late">Late</p>');
  await told();
  expect(unseen()).toEqual(["late"]);
  get("a").click();
  get("late").insertAdjacentHTML("afterend", '<p id="opened">Opened</p>');
  await told();
  expect(unseen()).toEqual(["late"]);
  await arrives("a");
  expect(unseen()).toEqual([]);

  get("tab").click();
  get("tab").innerHTML = `<section id="first">${WAIT}</section>`;
  await told();
  get("tab").insertAdjacentHTML("beforeend", '<section id="second">Second</section>'); // its request was faster
  await told();
  expect(unseen()).toEqual(["second"]);
});
