# One service on several nodes: the plan

Status: **accepted by the owner 2027-01-02**, being built. Decisions D511 to D519 are kept for it. Linear OXU-706.

A service runs on the nodes you choose, one numbered copy on each. The router, the private network, crons and workflow steps can then pick a node: by name, by a rule, or by what a machine has free at that moment.

## What is there already

| | Today |
|---|---|
| Services on different nodes talk to each other | Yes, `http://api.internal` from every node: directly, through the server, or over the node's own connection where UDP is blocked (D353, D427). Nothing to build |
| Replicas on several nodes | Yes (D356), on different nodes first, balanced by the router and by DNS |
| Terminal and files of one replica | A picker. The terminal counts from 0, files and DNS from 1. Becomes 1 everywhere |
| `1.api.internal` | Yes, but number 1 may be on another node after the next deployment |
| A dead node | Requests go to another replica within the same request (`placement.failover.*`) |
| Missing | A fixed node for each number, rules that choose a node, volumes and variables per node, logs and charts per node, crons and steps on chosen nodes |

Words: a **copy** is the service on one node. A **node** is a machine.

## 1. Choosing nodes (D511)

**Where it runs** in the service's settings:

| Choice | Meaning |
|---|---|
| Anywhere | As now: a number of replicas, Kild picks |
| By region | As now |
| On these nodes | Tick nodes. Each has a stepper, 1 by default |
| On each node | Every node, also those added later. Can be limited by a label or by needs (part 4) |

- **A number belongs to a node for good.** `api-2` is the same machine after every deployment. A number is used again only when its node comes back, or by hand.
- **Updates go node by node** (`deploy.nodes.at_once`, 1). If the first one fails, the others keep the old version and the first one goes back to it.
- **A node that is off holds nothing up.** The deployment is live with "2 of 3 nodes", and the third catches up when it is back.
- **A copy of a lost node does not start elsewhere.** It was chosen for that machine. Anywhere and By region keep today's behaviour.
- **Labels for nodes** (`ssd`, `office`), on the node's page, in its menu and `kild nodes set --label`.
- The node's page and the drain dialog get **If this node goes down**: which services stop, which go on elsewhere, and who takes the visitors. It is computed from the same rules the router uses, nothing is stopped.

## 2. Views per node

- **Terminal:** tabs or a split, one per node. **Type into all** sends each key to every open terminal. It is off by default, and a coloured frame shows when it is on.
- **Logs:** filter by node, a small tag on each line once there is more than one.
- **Metrics:** one line per node, or all together. In queries `by node`.
- **Menu of a copy:** open terminal, logs, restart this copy, take it out of the balancer, copy its address, mention to agent.
- The card on the canvas stays one card, with a mark per node.

## 3. Traffic (D512, D513)

### From outside

Each domain and port has **Balanced** (default), **One node** or **By rules**.

**If it fails, use another node** is on by default. It retries by itself only when nothing of the request reached the app, or when the method can be repeated (GET, HEAD). Otherwise the visitor gets the error, because a payment must not run twice.

### Router rules

Rules get a new action, **Send to nodes**. It sits in the same ordered list as redirects and headers:

```yaml
routerRules:
  - id: render
    when: { field: path, op: prefix, value: /render }
    then:
      type: nodes
      required: [{ type: gpu, status: available }]
      prefers: [ramFree]
      atMost: 4          # requests at once per node, the rest goes to the next one
      fallback: none     # no other node: 503 with Retry-After
  - id: uploads
    when: { field: path, op: prefix, value: /upload }
    then: { type: nodes, nodes: [berlin-1], fallback: [berlin-2] }
  - id: no-fallback
    when: { field: path, op: equals, value: /admin }
    then: { type: nodes, fallback: none }   # changes only this, nodes stay as the domain has them
```

| Field | |
|---|---|
| `nodes`, `required`, `prefers` | Which nodes: by name, region, label or by what they have (part 4) |
| `balance` | `even`, `least_busy`, `fastest`, `closest` (the router's own node first), `same_visitor` (cookie, header or address), `weights` |
| `atMost`, `queue` | Requests at once per node, and how long one may wait for a place |
| `fallback` | `any` (default), a list in order, or `none` |
| `failOn` | `connect` (default), also `502,503,504` or a time without an answer |

- **A later rule wins, field by field**, as in [Cloudflare's load balancing rules](https://developers.cloudflare.com/load-balancing/additional-options/load-balancing-rules/create-rules/index.md). So one rule can only turn the fallback off.
- **The router never asks for measurements.** The server works out each rule's nodes every few seconds and sends the list. If the server is off, the last list stays.
- `least_busy` looks at two random nodes and takes the one with fewer open requests, which [holds up when the numbers are a little old](https://brooker.co.za/blog/2012/01/17/two-random/).
- **Try a request** shows the node it would go to, why, and who is next if that one fails.
- A rule that no copy can meet is shown as a warning when it is saved, not when the first visitor arrives.
- Canary and blue-green choose the version first, then the node. With **On these nodes** and **On each node** a canary is whole nodes: "1 of 4 nodes" instead of a percentage of replicas.
- TCP and UDP have no path, so they get `nodes`, `balance` and `fallback` only. Routers other than Caddy get what they can do, and the setting says what is missing.

### Inside the project

| Name | Leads to |
|---|---|
| `api.internal` | The generic address: **Balanced** (default), **Same node first** or **Always berlin-1**, with the same fallback switch |
| `api-2.internal`, `2.api.internal` | Copy 2, never another |
| `berlin-1.api.internal` | The copy on that node |
| `all.api.internal` | Every copy that is ready. For programs that form a cluster |

- A service that is really called `api-2` keeps its name. Kild says so where it shows the addresses.
- **Same node first** uses another node when there is no copy, like [Kubernetes' PreferSameNode](https://www.kubernetes.dev/resources/keps/3015/). It is not the default, because one busy caller would load one copy.
- This is DNS, so it decides per connection and cannot see a path. A program that keeps one connection open stays on one copy.
- **Router rules inside too** is a switch, off by default (owner). `api.internal` then goes through the router on the caller's own node: path rules and `atMost` work between services, for HTTP only, at the cost of one more hop.

## 4. What a machine needs to have (D514)

One small language for router rules, workflow steps, crons and **Where it runs**. It is one pure function with one list of reasons, like `placement.Decide`.

```ts
required: [
  { type: "ram", amount: "5gb+", includeSwap: false },
  { type: "gpu", status: "available", memory: "16gb+" },
],
prefers: [
  { type: "label", is: "nvme" },
  "ramFree",
  "diskIOFree",
],
preferOptions: {
  default: "roundrobin",
  resourcesFreeType: "percentage",
  significant: "10%",
},
```

**`required`** leaves machines out. **`prefers`** sorts the rest. An entry is a wish (an object, met or not) or a measurement (a word, more is better). The first entry that makes a real difference decides, then the next. When none does, `default` decides.

The owner's sketch had `prefers: [...]` for wishes and `prefer: [...]` for measurements. They are one list here: two names that differ by one letter get mixed up, and only one list can say which of the two comes first.

| `type` | Fields |
|---|---|
| `ram` | `amount`, `includeSwap`, `of: "free"` (default) or `"total"` |
| `cpu` | `cores`, `of`, `arch` |
| `gpu` | `status`, `model`, `memory`, `count` |
| `disk` | `free`, `kind: "ssd" \| "hdd"`, `volume` |
| `load` | `below: "70%"` |
| `node`, `region`, `label` | `is`, `not` |
| `near` | `service: "db"`: the node where that service or volume is |
| `step` | `same: "download"` or `not: "download"`: the node that did that step |

Amounts: `"5gb+"`, `"5gb-"`, `"5gb..20gb"`.

| Measurement | |
|---|---|
| `ramFree`, `swapFree`, `cpuFree`, `diskFree` | Known today |
| `diskIOFree`, `networkFree` | New: how much of the time the disk is busy, and bytes per second against the link's speed |
| `gpuFree`, `gpuMemoryFree` | From the GPU package |
| `fewestSteps`, `fastest` | Running steps, and how long this step took on each node before |

| `preferOptions` | |
|---|---|
| `default` | `roundrobin`, `random`, `fewestSteps` |
| `resourcesFreeType` | `percentage` (default) or `amount` |
| `significant` | A smaller difference counts as equal. `"10%"`, or an amount like `"1gb"` |
| `wait` | How long to wait when no machine fits now. `"10m"` |
| `ifNone` | After that: `fail` (default) or `any`, which drops the `required` list |

- **What is asked for is also held.** Two steps that want 5 GB in the same second would both see the same free 5 GB. So Kild counts what running steps asked for, until they end. It is a count for choosing, not a limit: a step that takes more is not stopped.
- **A free GPU** means this service's copy has a card there and no other step that asked for a GPU runs on it.
- Measurements are averaged over ten seconds, so one peak moves nothing. A node with old numbers counts as unknown, and comes last.
- `kild nodes match --required 'ram 5gb+'` and a live line in the editors show which nodes fit right now and why the others do not.

## 5. Workflows (D515)

```ts
await step.run("encode", { on: "auto", required: [{ type: "gpu", status: "available" }], prefers: ["ramFree"] }, encode);
await step.run("upload", { on: { step: "encode" } }, upload);     // where its files are
await step.run("clear", { on: "each" }, clearCache);              // one result per node
await step.run("legacy", { on: "berlin-1" }, legacy);
```

The same in Python and Go.

- **`on`**: `"auto"`, a node, a region, a label, `{ step }` or `"each"`. Giving `required` or `prefers` alone means `auto`. Without any of it, everything is as now.
- **The service has to run there** (owner). Kild starts no copy for a step. If no node it may use has one, the step fails at once: "api isn't on berlin-1. Add it under Where it runs."
- A sleeping copy is woken. An old version that is kept for its runs wakes on the node the step needs.
- **No free machine:** the step waits for `wait`, and the run shows what it waits for. [Temporal warns](https://docs.temporal.io/design-patterns/worker-specific-taskqueue) that such a step otherwise waits for good.
- **A node dies during a step:** the next try goes to another node, if `required` allows one.
- **`"each"`** gives `[{ node, result } | { node, error }]`. `enough: 2` ends it once two are done.
- **`step.spread(name, list, options, fn)`** gives each entry of a list to a node that is free, and the next one when it is done. For rendering frames or encoding files.
- Defaults for all steps of a workflow in its definition, so nobody repeats them.
- The timeline shows each step's node, and **Why here?** keeps what was decided.

In the protocol, a step gets a field `on`. An SDK that sends it does not do the step right away (rule 5), it names it and Kild asks the right copy. Older SDKs do not send it.

## 6. Crons (D516)

- **Any node** (now), **auto** with the same needs, **chosen nodes**, or **each node**.
- One row per run in the history, with the nodes inside. It failed if one of them did; a switch says "fine if one succeeds".
- Run now and Stop can pick nodes. Overlap counts per node. A node that is off is recorded as missed, and runs late only with `deploy.cron.starting_deadline`.

## 7. Volumes (D517)

**A volume belongs to one service on one node** (owner). More nodes need more volumes.

- Adding a node to a service with volumes shows **Create its volumes**, on by default: same name with the node behind it, same path and settings. They start empty (owner), or as **a copy of berlin-1's**, which uses the copier of Move to another node.
- **Linked volumes** share their settings: size, backup schedule, alerts, snapshots, driver options. What is made by the button is linked. Names, data, backups and restores are each volume's own.
- Changing one says "Also changes 2 linked volumes". **All or none:** before growing, every disk is checked. If one is too full, nothing changes and the message names it.
- **Unlink** is in the menu, for one or for all. Values stay as they are. **Link to…** asks whose settings win when they differ.
- Taking a node away keeps its volume and asks what to do with it. Nothing is deleted by itself.
- The canvas shows linked volumes as one stack that opens.
- Kild does not copy changes between volumes. Databases are refused here and point to [Postgres high availability](../site/src/content/docs/guides/postgres-high-availability.mdx), because three empty Postgres servers behind one address would lose writes.
- Volumes that are attached to two services today stay as they are. Only services on chosen nodes have the new rule.

## 8. Variables (D518)

**Per node:** right click on a variable, **Only on…** or **Add a value for…**.

- A variable can have values for nodes, labels or regions. The closest wins: node, label, region, then the normal value. Two labels with different values on one node are refused when saved.
- **Only on…** leaves the variable out everywhere else.
- The row shows small node marks and opens to its values. Secrets work the same way.
- Changing a node's value restarts that copy only.
- An image is built once for all nodes, so a value per node is not there during the build. The editor says so if the build uses that variable.
- Another service that refers to `${{api.KEY}}` gets the normal value. If there is none, the message says on which nodes it exists.
- `kild vars set KEY=… --node berlin-1`, and in the project file.

**Set by Kild:**

| Variable | |
|---|---|
| `KILD_NODE` | The node's name. New |
| `KILD_GENERIC_INTERNAL_ADDRESS` | `api.internal`, routed as chosen in part 3. New |
| `KILD_PRIVATE_DOMAIN` | On chosen nodes: this copy's own name, `api-2.internal`. Everywhere else as now |
| `KILD_NODE_LABELS`, `KILD_PEERS_ADDRESS` | The labels, and `all.api.internal`. New |

- `${{api.KILD_PRIVATE_DOMAIN}}` **in another service stays `api.internal`**, or every caller would be tied to one node.
- `RAILWAY_PRIVATE_DOMAIN` stays generic, as on Railway.

## 9. When needed (D519)

A copy on a chosen node can have the switch **When needed**. It is then prepared but stopped. Kild starts it when there is too much to do, and stops it again afterwards.

### The rule

| Setting | Values | Default |
|---|---|---|
| Measure | **Service use**: against the service's own limits. **Instance use**: against the whole machine | Instance use |
| CPU, RAM | 1 to 100 %, or Ignored | 60 % |
| RAM with swap | On: used memory and swap, of both together | Off |
| Network, disk activity, GPU | 1 to 100 %, or Ignored | Ignored |
| When | **Any** of them is over its limit, or **All** | Any |
| On at least | 1 to 100 % of the nodes | 70 % |
| Of which nodes | **Those it runs on**, or **All nodes** (only with Instance use) | Those it runs on |
| Also when one of its nodes is down | On, off | On |

- **Each node counts once**: it is over when Any (or All) of the chosen values are. The share is rounded up: 70 % of 2 nodes are both, of 1 node is that one.
- **The stopped copy's own node never counts.** It is idle because the copy is stopped, so with three nodes 70 % could never be reached.
- **Service use without a limit** has nothing to compare with. That row says "No limit set", counts against the machine, and offers **Set a limit**.
- **A node that does not report** is not over and does not count in the share. The row says so. If none reports, nothing is started or stopped.
- **At least one copy runs always.** The last switch cannot be turned on, and says why.
- Each node has its own rule. A new one begins with the last one used in this service, and **Use for all** copies it to the others.

### Starting and stopping

- **Start:** over the limit for `deploy.needed.start_after` (30 s). With several such copies one at a time, on the node with the most free (part 4). The next one only when the first is ready and has been measured for a while.
- **Not where it would make things worse:** a node that is over the limit itself is passed over, with the reason.
- **Stop:** under the limit by `deploy.needed.margin` (10 points) for `deploy.needed.stop_after` (5 min), for every chosen value, and only if the others would stay under it after taking over what this copy does (CPU and network; memory does not move). It runs at least `deploy.needed.run_at_least` (5 min). One at a time, the last started first.
- It gets visitors when it is healthy, and is taken off routes and names and drained before it stops, as in an update.
- **Start now** and **Stop now** in the menu. By hand it stays on for `deploy.needed.by_hand` (1 h).
- **Prepared** means: the image of the active version and its volume are on the node. An update only refreshes them.
- **If it fails to start**, the next one is tried, and this one again with the growing wait of any crashed copy. It is an issue only if it was needed.
- While the service sleeps nothing is started. Waking starts the copies that run always.
- The server decides. If it is off, everything stays as it is. What was decided is saved, so a restart neither forgets a running copy nor starts one twice.

### What one sees

- **In Where it runs**, each ticked node has the switch beside its stepper. Turning it on opens the rule below the row: one sentence that reads like the rule ("Starts when **any** of these is over its limit on at least **70 %** of **the nodes it runs on**"), whose bold parts are controls, and a row per value. A row is a live gauge: every node is a dot at what it uses now, the limit is a handle on the same line, and dots behind it turn orange. Dragging it to the end, or the switch at the row, makes it Ignored.
- **Under it, what it would do:** "Now: 1 of 2 nodes is over. It would not run." and a strip of the last 7 days: "Would have run 3 times, 2 h 10 min in all". Moving a handle moves the strip. If it would have run nearly always or never, it says so and suggests a limit.
- On the card and in the node's list the copy is a quiet hollow dot with "When needed". While it runs, hovering says since when and why.
- Right click on a copy or a ticked node: When needed, Start now, Stop now, Edit the rule.
- Starts and stops are marks in the service's graphs, entries in the activity with the numbers that led to it, and two webhook events of their own, off by default.
- `kild service set <service> --when-needed berlin-2 --measure service --cpu 70 --ram 80 --nodes 50%`, and the same in the API and the service's file.

### With the other parts

- **Router rules (part 3):** a stopped copy is like a node that is off. A rule that names only such nodes takes its fallback, and the editor says so.
- **Steps and crons (parts 5 and 6):** a stopped copy does not take them. Choosing one says so.
- **Volumes (part 7):** it has its own, like any copy. On a start after weeks its data is as old as that.

## What can go wrong

| Case | What happens |
|---|---|
| The server is off | Routers keep their last lists. Names work. No steps, crons or wakes, as today |
| Every node that a rule allows is off | The fallback, or 503 with the rule's name in the access log |
| A node comes back with an old version | It gets no visitors until it has the new one |
| Removing a node that a rule, a variable or a cron names | The dialog lists them. Afterwards they are marked, and do not silently mean "any" |
| Renaming a node | Settings keep its id. `KILD_NODE` and `<node>.api.internal` change with the next restart |
| `On each node` and a node with another processor | Left out with the reason, as in Why here? |
| Kild restarts while a step waits for a machine | What was asked for is saved with the step. Held amounts are counted again from the running steps |
| Two nodes free up at once | One transaction gives a step to one node |
| A name with a node that is called like a number | Refused for new nodes, the number wins |
| One node, or nodes switched off | None of this is shown, and nothing changes |

## Not in it

- Functions and microVM services stay on the server.
- No data is synchronised between volumes.
- A Kubernetes cluster counts as one place. Inside it, the cluster chooses.
- Moving a running request or step to another machine.

## Order

| | Contains | Needs |
|---|---|---|
| A | Part 1, the names and `KILD_*` variables, number 1 everywhere | |
| B | Part 4: the language, labels, the two new measurements | |
| C | Part 3: domains, router rules, private network | A, B |
| D | Part 7: volumes | A |
| E | Part 8: values per node, and part 2: the views | A |
| F | Parts 5 and 6: workflows in three languages, crons | A, B |
| G | Part 9: copies that start when needed | A, B |

A and B start together, the rest after them side by side. Each one is reviewed and lands by itself.

## Sources

- Every node gets one, also later ones: [Docker Swarm's global services](https://docs.docker.com/engine/swarm/how-swarm-mode-works/services/)
- Hard and soft wishes: [Nomad's affinities](https://developer.hashicorp.com/nomad/docs/job-specification/affinity), which place the job even when no wish is met
- The nearest copy: [Fly.io's private network](https://fly.io/docs/networking/private-networking), [KEP-3015](https://www.kubernetes.dev/resources/keps/3015/)
- Old measurements and herds: [Marc Brooker](https://brooker.co.za/blog/2012/01/17/two-random/), [Mitzenmacher](https://www.eecs.harvard.edu/~michaelm/NEWWORK/postscripts/oldinfo-jver-submit.pdf)
- Steps on one machine: [Temporal](https://docs.temporal.io/design-patterns/worker-specific-taskqueue), [Windmill's tags](https://www.windmill.dev/docs/core_concepts/worker_groups)
- Any value starts, all must agree to stop, and a wait before stopping: [Kubernetes](https://kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale), [AWS](https://docs.aws.amazon.com/autoscaling/ec2/userguide/as-scaling-target-tracking.html)
- Starting and stopping prepared machines one at a time: [Fly.io](https://fly.io/docs/reference/fly-proxy-autostop-autostart/), and [what goes wrong there](https://community.fly.io/t/machine-auto-stop-start-flapping/15919)
- Rules over a balancer: [Cloudflare](https://developers.cloudflare.com/load-balancing/additional-options/load-balancing-rules/create-rules/index.md)
