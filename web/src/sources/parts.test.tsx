import { renderToStaticMarkup } from "react-dom/server";
import { expect, it } from "vitest";
import { AccountChip } from "./parts";

it("a connected account is its login, with no picture or initial", () => {
  const el = document.createElement("div");
  el.innerHTML = renderToStaticMarkup(<AccountChip account={{ login: "octo", providerId: "p" } as never} connectUrl="" compact />);
  expect(el.textContent).toBe("@octo");
  expect(el.querySelector("img")).toBeNull();
});
