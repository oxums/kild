// The app of crash.ts. Each step says that it runs and when it ends, and the workflow says what it was given for each step.
// They say it to crash.ts, which is outside of everything that is killed.
import { PATH, serve, workflow } from "../../sdk/workflows/ts/src/index";

declare const VERSION: string; // "one" or "two", set by bun build --define
const { NOTES, PORT, KILD_REPLICA_ID } = process.env;
const say = async (...words: unknown[]) => (await fetch(NOTES!, { method: "POST", body: words.join(" ") })).text();

const order = workflow<{ n: number }>("order", async ({ event, step }) => {
  const { n } = event.data;
  const given = (name: string, result: unknown) => say("given", n, name, VERSION, result);
  const work = (name: string, ms: number) => step.run(name, async () => {
    const id = crypto.randomUUID().slice(0, 8);
    const time = await say("ran", n, name, VERSION, id, KILD_REPLICA_ID);
    await Bun.sleep(ms);
    await say("ended", n, name, VERSION, id, KILD_REPLICA_ID);
    if (name === "charge" && n % 10 === 0 && time === "1") throw new Error("the first try of every tenth order fails");
    return id;
  });
  await given("reserve", await work("reserve", 200));
  const [charge, mail] = await Promise.all([work("charge", 300), work("mail", 100)]);
  await given("charge", charge);
  await given("mail", mail);
  await step.sleep("rest", 1000 * (1 + (n % 8)));
  const paid = await step.waitForEvent("paid", { event: "order.paid", match: n, timeout: "1h" });
  await given("paid", paid?.data.n);
  await given("ship", await work("ship", 400));
});
const nap = workflow("nap", async ({ step }) => step.sleep("long", "30d"));

process.on("SIGTERM", () => process.exit(0));
Bun.serve({ port: PORT, routes: { [PATH]: serve([order, nap]) }, fetch: () => new Response("shop") });
