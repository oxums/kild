// testdata/README.md in JavaScript; the bun preset uses it too.
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

export default {
  async fetch(req, env) {
    const url = new URL(req.url);
    console.log("called " + url.pathname);
    const text = { "content-type": "text/plain" };
    switch (url.pathname) {
      case "/headers": {
        const headers = new Headers({ ...text, "x-one": "1" });
        headers.append("set-cookie", "a=1");
        headers.append("set-cookie", "b=2");
        return new Response("made", { status: 201, headers });
      }
      case "/empty":
        return new Response(null, { status: 204 });
      case "/throw":
        throw new Error("boom");
      case "/stream":
      case "/cut": {
        const enc = new TextEncoder();
        const body = new ReadableStream({
          async start(c) {
            c.enqueue(enc.encode("one\n"));
            await sleep(url.pathname === "/cut" ? 100 : 1000);
            if (url.pathname === "/cut") return c.error(new Error("cut here"));
            c.enqueue(enc.encode("two\n"));
            c.close();
          },
        });
        return new Response(body, { headers: text });
      }
      case "/slow":
        await sleep(1000);
        return new Response("done");
      default:
        return Response.json({ method: req.method, path: url.pathname, query: url.search.slice(1), body: await req.text(),
          trigger: req.headers.get("x-kild-trigger"), token: env.KILD_TRIGGER_TOKEN ?? process.env.KILD_TRIGGER_TOKEN ?? null, greeting: env.GREETING });
    }
  },
  scheduled(event) {
    console.log(`scheduled ${event.cron} ${event.scheduledTime}`);
    if (event.cron === "throw") throw new Error("boom");
    if (event.cron === "no-retry") event.noRetry();
  },
  queue(batch) {
    for (const m of batch.messages) {
      console.log(`message ${m.id} ${m.attempts} of ${batch.queue}`);
      if (m.body?.throw) throw new Error("boom");
      if (m.body?.retry) m.retry();
      else m.ack();
    }
  },
};
