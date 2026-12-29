// "Mention to agent" (D453): the chat and the text that are there stay.
import { beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@/api/api";
import { setAppContext } from "@/app/context";
import type { AssistantApi } from "./api";

const send = vi.hoisted(() => vi.fn());
vi.mock("./api", () => ({ assistantApi: { send, list: async () => [] } satisfies Partial<AssistantApi> }));
const { getAssistant, mention, newConversation, send: say, setDraft, placeDraft, setMinimized, closeAssistant } = await import("./store");

const api = { kind: "service", id: "res_1", name: "api", environmentId: "env_1", projectId: "prj_1" } as const;

beforeEach(() => {
  setAppContext({ projectId: "prj_1", envId: "env_1" });
  newConversation();
  setDraft("", []);
  closeAssistant();
  send.mockReset();
});

describe("mention", () => {
  it("opens a closed panel, adds at the end and asks for the caret there", () => {
    setDraft("why is");
    const before = getAssistant().focus;
    mention(api);
    expect(getAssistant()).toMatchObject({ open: true, minimized: false, draft: "why is @api ", atEnd: true, focus: before + 1 });
    expect(getAssistant().mentions[0]).toMatchObject({ id: "res_1", label: "api" });
  });
  it("brings a folded panel back and does not add the same thing twice", () => {
    mention(api);
    setMinimized(true);
    mention(api);
    expect(getAssistant()).toMatchObject({ minimized: false, draft: "@api " });
  });
  it("sends ids beside the text, and only of what is still in it; an answer in between keeps the new text", async () => {
    mention(api, { ...api, id: "res_2", name: "web" });
    setDraft("look at @api please");
    let finish = () => {};
    send.mockImplementation(() => new Promise<void>((r) => (finish = r)));
    const answer = say(getAssistant().draft, { environmentId: "env_1" });
    expect(send.mock.calls[0]![0]).toMatchObject({ text: "look at @api please", mentions: [{ kind: "service", id: "res_1", environmentId: "env_1", label: "api" }] });
    expect(send.mock.calls[0]![0].mentions).toHaveLength(1);
    expect(getAssistant()).toMatchObject({ streaming: true, draft: "" });
    mention({ ...api, id: "res_2", name: "web" });
    expect(getAssistant().draft).toBe("@web ");
    expect(getAssistant().items).toHaveLength(2);
    finish();
    await answer.catch(() => undefined);
    expect(getAssistant().draft).toBe("@web ");
  });
  it("leaves the text alone when something else is sent", async () => {
    mention(api);
    send.mockResolvedValue(undefined);
    await say("I approved it. Continue.", {}, []).catch(() => undefined);
    expect(send.mock.calls[0]![0].mentions).toBeUndefined();
    expect(getAssistant().draft).toBe("@api ");
  });
  it("gives the message back when it is refused", async () => {
    mention(api);
    send.mockRejectedValue(new ApiError(400, "Not valid", "this message mentions 21 things"));
    await say(`${getAssistant().draft}?`, { environmentId: "env_1" });
    expect(getAssistant()).toMatchObject({ draft: "@api ?", streaming: false });
    expect(getAssistant().mentions).toHaveLength(1);
  });
  it("says where its things are when another environment is opened", () => {
    mention({ ...api, environment: "production" });
    setAppContext({ envId: "env_2" });
    placeDraft();
    expect(getAssistant().draft).toBe("@production: api ");
  });
});
