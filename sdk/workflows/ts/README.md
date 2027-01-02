# @kild/workflows

Functions that go on where they were: after a crash, after a deploy, after a week of waiting. [Kild](https://github.com/oxums/kild) stores the result of each step and calls your app again when there is something to do. No dependencies. Node 20 or newer, Bun, Deno and Workers.

```sh
npm install @kild/workflows
```

```ts
import { serve, workflow } from "@kild/workflows";

export const signup = workflow("signup", { on: { event: "user.created" } }, async ({ event, step }) => {
  const user = await step.run("create user", () => db.users.create(event.data));
  await step.sleep("wait a day", "1d");
  await step.run("remind", ({ key }) => mail.remind(user.id, { idempotencyKey: key }));
});

export const workflows = serve([signup]);
```

Answer `POST /.kild/workflows` with `workflows`, turn on **Workflows** in the service's settings and deploy.

[Every framework, the steps, failures and new versions](https://github.com/oxums/kild/tree/master/sdk/workflows#readme)
