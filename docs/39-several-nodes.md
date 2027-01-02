# One service on several nodes: the plan

Status: **accepted by the owner 2027-01-02**, being built. Decisions D511 to D518 are kept for it. Linear OXU-706.

Changed by the owner the same day: **replicas and this are one feature.** A service has replicas, and each one says where it runs. There is one word, one setting, one number for each and one place in the interface.

A service has replicas, each with a number of its own, and each on a node you choose or on one Kild picks. The router, the private network, crons and workflow steps can then pick a node: by name, by a rule, or by what a machine has free at that moment.

## What is there already

| | Today |
|---|---|
| Services on different nodes talk to each other | Yes, `http://api.internal` from every node: directly, through the server, or over the node's own connection where UDP is blocked (D353, D427). Nothing to build |
| Replicas on several nodes | Yes (D356), on different nodes first, balanced by the router and by DNS |
| Terminal and files of one replica | A picker. The terminal counts from 0, files and DNS from 1. Becomes 1 everywhere |
| `1.api.internal` | Yes, but number 1 may be on another node after the next deployment |
| A dead node | Requests go to another replica within the same request (`placement.failover.*`) |
| Missing | A fixed node for each number, rules that choose a node, volumes and variables per node, logs and charts per node, crons and steps on chosen nodes |

Words: a **replica** is one running instance of a service. A **node** is a machine.

## 1. Replicas and where they run (D511)

A service has replicas. Each one runs in one of these places, and they can be mixed:

| Place | Meaning |
|---|---|
| Any node | Kild picks, on different nodes first. If its node is lost, it starts on another. What every replica was until now |
| A region | The same, within that region |
| A node | It belongs to that node, as `berlin-1: 1` |
| Each node | One on every node, also on those added later. Instead of the others. Can be limited by a label or by needs (part 4) |

**In the interface** there is one section, **Replicas**, and the field of that name is gone from the other settings.

- One machine: a stepper, as simple as today.
- Several nodes: the same stepper, and **Choose where**. It opens the rows: Any node, each region, each node, each with a stepper, and the total on top. **On each node** is a switch over them.
- The stepper changes Any node, as long as nobody chose otherwise. Scaling elsewhere (menu, palette, `--replicas`, the assistant) changes the same number, and asks where only if no replica is on "any".

**What is true of every replica**, also with one machine and with Any node:

- **It keeps its number.** `api-2` is the same place after every deployment, and on a chosen node it is the same machine for good.
- It has its names (`api-2`, `2.api`), its line in logs and metrics, and its terminal.

**What is different for one that belongs to a node:**

- **Updates go node by node** (`deploy.nodes.at_once`, 1). If the first one fails, the others keep the old version and the first one goes back to it. Replicas of Any node and of regions are one step of such an update, the last one, done as today: all new ones start beside the old ones.
- **A node that is off holds nothing up.** The deployment is live with "2 of 3 replicas", and the third catches up when it is back.
- **If its node is lost it does not start elsewhere.** It was chosen for that machine.

Also in this part: **labels for nodes** (`ssd`, `office`), on the node's page, in its menu and `kild nodes set --label`. The node's page and the drain dialog get **If this node goes down**: which services stop, which go on elsewhere, and who takes the visitors. It is computed from the same rules the router uses, nothing is stopped.

### How replicas are stored (for the packages that use it)

**The setting** is two fields of `config`:

```jsonc
"replicas": 4,                                              // how many in all
"placement": {
  "replicas": { "any": 2, "region:eu": 1, "nd_a": 1 },      // where. Only there when it is not "all on any node"
  "needed": { "nd_a": { } },                                // that node's replicas are on standby (D519)
  "nodes": ["nd_b", "nd_c"], "spread": "pack"               // for "any" and regions: only these nodes, spread or pack. As today
}
"placement": { "each": true }                               // one on each node, and no number
```

- **`replicas: 3` stays valid for good**, in the API, the CLI, templates, Compose and imports. It is the total. Alone it means three on any node.
- **The total and the places always agree when they are saved.** Only the total is given: "any" becomes what the other places leave (`4` with one in a region and one on `nd_a`: two on any). Only the places are given: the total is their sum. Both are given and contradict each other: refused, with both numbers. A total smaller than what belongs to nodes and regions: refused, with how many are where.
- With `each` there is no number to set. Setting one is refused, and the message says to choose places first.
- A node is saved by its id, and a name is accepted. So no node may be called `any`, `all` or a number. A place with 0 is dropped.
- `needed` has one rule per node. This part keeps and passes the rules on without reading them; whoever decides when a replica is needed defines what is in them. At least one place stays without, and only a node that has replicas can have one.
- nodematch adds `placement.required` beside them.

**What was saved before is read as the same thing** and not rewritten: nothing restarts, nothing moves, and a project file in Git shows no change.

| Saved | Read as |
|---|---|
| `replicas: 3` | any: 3 |
| `replicas: 3`, `nodes: [a, b]` | any: 3, only on a and b |
| `regions: {eu: 2, us: 1}`, whatever `replicas` says | region eu: 2, region us: 1 |
| `spread` | As it is |

`regions` is still accepted and never written by Kild any more. Together with `placement.replicas` it is refused.

**Nobody reads these fields.** Everybody asks one function, in Go:

```go
package placement

func PlacesOf(r *domain.Resource) Places

type Places struct {
	Any     int
	Regions map[string]int // region → replicas
	Nodes   map[string]int // node id ("server": this one) → replicas
	Each    bool           // one on each node, and the three above are empty
	Among   []string       // Any and Regions only use these nodes, by id or name. Empty: all
	Spread  string         // "spread", "pack", "": placement.strategy
	Needed  map[string]json.RawMessage
}

func (p Places) Total() int   // 0 with Each: ask the engine how many nodes there are
func (p Places) Chosen() bool // some replica belongs to a node
```

**Going back to an older Kild** (`kild update rollback`, `--allow-downgrade`): it knows `replicas`, which is always the total, and not `placement.replicas`. So it runs the same number on any node, and one for On each node. It does not know gaps either: until the service is deployed again, a replica above the total goes on running without visitors. The guide says to deploy such services once after going back. Nothing is lost: back on the new version, the places count again.

**The numbers**, a record of kind `service.replicas` with the service's id. It is read only when replicas get their places, and changed in one transaction. A service that only ever had replicas on any node has none: its numbers are 1 to n.

```jsonc
{ "replicas": [ { "number": 1, "place": "any", "slot": 0 }, { "number": 2, "place": "region:eu", "slot": 0 }, { "number": 3, "place": "nd_a", "slot": 0, "name": "berlin-1" } ] }   // slot: the first, second... in that place
```

- At first: Any node, then the regions by name, then the server, then the nodes in the order they joined. A new one gets the lowest number that nobody has.
- **A node's number stays its own**, also after the node is taken out of the service. A machine that joins again under the name of one that was removed gets it back. The number of an any or region replica is free again when it is taken away, the highest one goes first.
- By hand: a number is given to another place, from the next deployment on.

**The workload** is still `<deployment>-<index>`, and the index is the number less one. So **there are gaps**: with numbers 1 and 3 there is no index 1. Nobody may count from 0 to n-1 any more, for no kind of service. `Engine.replicaSet(d)` gives the indexes there are.

**The placement book** has a row for every replica of a service with a chosen node, also on a server without other nodes. Else it is as today: no rows while there is one machine. `detail.place` is where the number belongs, as in the setting. One that belongs to a node is never placed elsewhere. States:

| `state` | `node` | |
|---|---|---|
| `placed` | set | As today. Also while that node is off: one that belongs to it starts there when it is back |
| `waiting` | empty | No node, or not its node, can take it now. `detail.reason` says why |
| `left_out` | empty | Only for one of each node, or one on standby: it is not there now, and nothing waits for it. Does not count in "2 of 3" |
| `live` | set | In a version that is still going from node to node: this replica has taken over |
| `yielded` | set | In the version it replaces: stopped, because the new one has taken over there. Starts again if the update fails |
| `standby` | set | The node has the image and the replica is stopped on purpose (D519). Not degraded and not in "2 of 3", in no name, route or health, never started by the supervisor, and nobody could wait for it |

**Standby** has two calls, for whoever decides when a replica is needed:

```go
func (e *Engine) StartReplica(ctx context.Context, envID, resID string, number int) error // standby → placed, then it starts, gets ready, and its names and routes follow
func (e *Engine) RestReplica(ctx context.Context, envID, resID string, number int) error  // off names and routes, drained, stopped → standby
```

- Called twice, the second changes nothing. StartReplica returns once the replica was told to start: `ReplicasIn` says when it is ready.
- While an update goes from node to node, both refuse with `store.ErrConflict` and the reason. So does RestReplica for the last one that runs, and StartReplica when the card of its GPU is taken.
- The row is written first. After a crash in between, the supervisor starts a replica that is `placed` and stops what is left of one that is `standby`.
- An update passes a replica on standby: it only gets the new image, and the update is through without it. One that runs at that moment is updated like the others, and goes on running.
- A service that sleeps wakes with the replicas that have no mark. The others are on standby again.
- On the server's own machine the image is not fetched ahead, since the container contract has no call for that. Nodes fetch it.

**An update** of a service with chosen nodes is two deployments and these rows, nothing else. For each node in turn, and for the any and region replicas together at the end: the new replica starts beside the old one (after it when both need the same GPU) and gets ready, its row becomes `live` and the old one's `yielded`, names and routes follow, the old one stops. After the last step the new version is Active and the old one drains as today. If a replica fails, the new deployment notes why (`snapshot.back`) and goes the same way back, also over steps that were done: a service never stays on two versions. After a crash the rows say where it was. Services without a chosen node are updated as today, all at once. So is the one deployment that first gives a service a chosen node.

Three cases:

- **A node that was off catches up after the version is Active.** What goes wrong there is that replica's own trouble. The others keep the new version, the replica shows why it failed, and it is tried again with the growing wait of any crashed replica (`deploy.restart.backoff.*`). It does not stop trying while another one works. The deployment counts as crashed only when none of its replicas works. The same is true of any replica on a chosen node that crashes later.
- **A newer deployment comes during an update.** As long as nothing was taken over, it replaces the older one at once, as today. After that it builds, then waits, and says for what: "Waits until the update before it is through (2 of 5 done)", with **Cancel that update** beside it (its page, its menu, `kild service <service> deployments abort`). Cancelling goes back step by step, and then the newer one starts.
- **An update that stands still.** It always ends by itself, because each step is tried once and each part of that has a limit:

| Part | Limit | Then |
|---|---|---|
| Image and start | `deploy.start.prepare_timeout` | Back |
| Health check | `healthcheckTimeout` of the service | Back |
| A node goes away meanwhile | As soon as it counts as unreachable (`cluster.heartbeat.timeout`) | Its own replicas are left out and catch up later. Any and region replicas get another node |
| The old replica does not stop | Its grace period and a moment | If both need the same GPU: back. Else the new one works already, and the supervisor ends the old one |
| On the way back, the old replica does not get ready | The same two limits | It goes on with the next step. The old replica is tried again like any crashed one |
| No place is there at all | None, nothing was touched yet | It waits and says so, as today. A newer one replaces it, and it can be cancelled |

**Who asks** how the replicas are uses one function, for every service and with one machine too. One query for an environment, the rest is in memory:

```go
func (e *Engine) ReplicasIn(ctx context.Context, envID string) (map[string][]Replica, error) // by service, numbers in order

type Replica struct {
	Number         int    // as people see it, from 1
	Index          int    // Number-1, as in workload ids and the API's replica
	Place          string // "any", "region:eu" or a node's id: where its number belongs
	Node, NodeName string // "server" or an id. Where it runs, or belongs while it waits. "": no node has it
	Region         string
	Fixed          bool   // it belongs to the node
	Deployment     string // the version it runs, not the same for all during an update
	Workload       string
	Address        string // on the private network. "": nobody can reach it now
	State          ReplicaState // ready, starting, unhealthy, failed, unreachable, waiting, left_out, standby, sleeping, paused
	Reason         string
}

func (r Replica) Counts() bool // one of the m in "n of m"
```

- **Values of one replica.** The snapshot keeps a mark where a value differs per replica (`KILD_NODE`, its own `KILD_PRIVATE_DOMAIN`, also inside other variables and files). `Engine.replicaEnv` fills them in when the replica starts, and is where values per node (part 8) go. Everybody else who opens a snapshot gets the generic value.
- **Names.** A replica has `2.api`, `berlin-1.api` and `api-2?`, and while it is ready `api` and `all.api`. A name with `?` is answered only when nobody has it without: so a service that is really called `api-2` wins, on every node and without the server. Running services get the new names with their next deployment.
- **Volumes:** one replica, as today, until part 7. Then a chosen node's replica has the volume whose lease is on that node. Any node and a region stay at one replica with a volume.
- **Sleep:** the rows go, the numbers stay, and it wakes in all its places whose nodes are on. An old version kept for workflows has one replica, in one of its places.
- **One limit:** `placement.replicas.max` (100), for every service and every place together. It replaces the fixed 10. `quota.*` counts as before.

## 2. Views per node

- **Terminal:** tabs or a split, one per node. **Type into all** sends each key to every open terminal. It is off by default, and a coloured frame shows when it is on.
- **Logs:** filter by node, a small tag on each line once there is more than one.
- **Metrics:** one line per node, or all together. In queries `by node`.
- **Menu of a replica:** open terminal, logs, restart this one, take it out of the balancer, copy its address, mention to agent.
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
- A rule that no replica can meet is shown as a warning when it is saved, not when the first visitor arrives.
- Canary and blue-green choose the version first, then the node. When replicas belong to nodes, a canary is whole nodes: "1 of 4 nodes" instead of a percentage of replicas.
- TCP and UDP have no path, so they get `nodes`, `balance` and `fallback` only. Routers other than Caddy get what they can do, and the setting says what is missing.

### Inside the project

| Name | Leads to |
|---|---|
| `api.internal` | The generic address: **Balanced** (default), **Same node first** or **Always berlin-1**, with the same fallback switch |
| `api-2.internal`, `2.api.internal` | Replica 2, never another |
| `berlin-1.api.internal` | The replicas on that node |
| `all.api.internal` | Every replica that is ready. For programs that form a cluster |

- A service that is really called `api-2` keeps its name. Kild says so where it shows the addresses.
- **Same node first** uses another node when there is no replica, like [Kubernetes' PreferSameNode](https://www.kubernetes.dev/resources/keps/3015/). It is not the default, because one busy caller would load one replica.
- This is DNS, so it decides per connection and cannot see a path. A program that keeps one connection open stays on one replica.
- **Router rules inside too** is a switch, off by default (owner). `api.internal` then goes through the router on the caller's own node: path rules and `atMost` work between services, for HTTP only, at the cost of one more hop.

## 4. What a machine needs to have (D514)

One small language for router rules, workflow steps, crons and where a service's **replicas** run. It is one pure function with one list of reasons, like `placement.Decide`.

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
- **A free GPU** means this service's replica has a card there and no other step that asked for a GPU runs on it.
- Measurements are averaged over ten seconds, so one peak moves nothing. A node with old numbers counts as unknown, and comes last.
- `kild nodes match --required 'ram 5gb+'` and a live line in the editors show which nodes fit right now and why the others do not.

### The shape (for the packages that use it)

Saved as JSON wherever needs are allowed, under these three names. `core/nodematch` reads, checks and decides.

```jsonc
{
  "required": [{ "type": "ram", "amount": "5gb+" }, { "type": "label", "is": ["ssd", "nvme"] }], // all of them; a list: any of it
  "prefers": [{ "type": "near", "service": "db" }, "ramFree"],                                  // wishes and measurements, in order
  "preferOptions": { "default": "roundrobin", "resourcesFreeType": "percentage", "significant": "10%", "wait": "10m", "ifNone": "fail" }
}
```

- **Amounts:** `"5gb"` and a plain number mean "at least", as `"5gb+"`. Units count in 1024, as everywhere in Kild. `cores` and `count` are written the same way: `4`, `"4+"`.
- **Names:** nodes and services are saved by id. A name is accepted and turned into the id when it is saved.
- **`significant`** in percent means points of the machine's size with `percentage`, and a share of the best value with `amount`. An amount like `"1gb"` needs `resourcesFreeType: "amount"`, else saving is refused.

```go
package nodematch

type Needs struct {
	Required []Need  `json:"required,omitempty"`
	Prefers  []Wish  `json:"prefers,omitempty"` // a Need, or the name of a measurement
	Options  Options `json:"preferOptions,omitzero"`
}

func (n Needs) Check(k Known) []Problem // what is wrong with it, each with its path and fix. Known: nodes, regions, labels, services

// Match is the only code that decides. No clock, no I/O, the same input gives the same answer.
func Match(q Question, machines []Machine) Answer

type Question struct {
	Needs
	Near map[string][]string // service or volume id: the nodes it is on now
	Done map[string][]string // step: the nodes that did it
	Seed uint64              // for default: random
}

type Machine struct {
	ID, Name, Region, Arch string
	Labels                 []string
	Out                    string // why it takes nothing now; "": it does. The caller's reasons go here too: no replica of the service, full
	There                  bool   // what asks is on it already: what it takes itself is no reason against it
	RAM, Swap, CPU, Disk, DiskIO, Network Measure
	DiskKind               string             // ssd, hdd; "": unknown
	Volumes                map[string]Measure // for disk with a volume
	Cards                  []Card             // Card.Yours: it may be used by what asks. A service: nobody has it. A step: its replica has it
	Held                   []Hold
	Took                   time.Duration // how long this step took here before; 0: never
	Turn                   uint64        // when it was last chosen, for roundrobin; 0: never
}

type Measure struct { // averaged by the caller; the zero value is unknown
	Free, Total float64
	Known       bool
	Why         string // why it is not known: too old, or an agent that does not say
}

type Answer struct {
	State  State  // fits; later: none now, so waiting makes sense; never: none of these machines can ever
	Reason string // one sentence
	Order  []Place // every machine: those that fit, the best first, then the others. Place: ID, Name, State, Reason
}

// Book keeps what was asked for. Take decides and holds in one go, so two askers never get the same last place.
func (b *Book) Take(ctx context.Context, by Owner, q Question, machines func() []Machine) (Answer, error)
func (b *Book) Release(ctx context.Context, by Owner) error // may be called twice
func (b *Book) Watch(kind string, running func(ctx context.Context, ids []string) (map[string]bool, error))
```

- **The order is found by taking the best one away again and again.** For a place, each entry keeps the machines that are within `significant` of the best one that is left, and the next entry decides among those. Machines are never compared in pairs, so no circle is possible. The second place is who would be first if the first were gone, so it can be used as the list of fallbacks.
- **Held amounts.** What a step takes is missing from the measurement as well, and must not count twice. So free is the smaller of two numbers: what is measured now, and what would be free if the running steps used nothing, less what all of them asked for. The second number is set when a step begins: what is measured then, plus at most what those that run, and those that ended since the oldest report in the average, asked for. Only the newest hold's number counts, because an older one may be from a time when services had less. The reason says so ("5.0 GiB held by 2 steps"), so nobody wonders why a machine with free memory is passed over. Where both mistakes are possible, it says no for a moment rather than yes twice.
- **Who releases.** `Owner{Kind, ID}` is one try of a step (`step`, `run/pos/attempt`). It is saved before the step starts. Whoever took it releases it when that try ends, however it ends. At each start of Kild, and every `nodes.match.recheck`, the Book asks each kind through `Watch` which of its owners still run, and releases the rest. What was taken within `nodes.match.begin_within` is left alone, as its work may only just begin. If that question fails, everything stays held.
- **Round robin** counts for a machine, not for who asks: the one that was chosen longest ago is next. So two callers share the machines instead of both starting at the first. After a restart it begins anew.
- **`wait` and `ifNone` are the caller's**, as only it can wait. `later`: try again when `node.changed` comes, when something is released, or after `nodes.match.recheck`. `never`: do not wait. `ifNone: "any"`: ask again without `required`.
- **Replicas** ask when one is placed. `config.placement.required`, the same list, limits every place: any node, a region, a single node and On each node. It is read with `PlacesOf(r).Required`, and `deploy.Fleet.Fit` answers it.
  - On each node with `required: [{ "type": "label", "is": "ssd" }]` means one on each node with that label, also on one that gets the label later. A node that can never have what is required is `left_out`; one that only lacks it now is `waiting`, and gets its replica when it has it.
  - A replica that runs never leaves because something changed. What was taken from a node, such as a label, counts from the next deployment.
  - On a node where the service runs already, only what the node **is** counts (label, region, processor, all memory), not what is free: the replica that is replaced uses it.
  - With one machine it counts for nothing, as everything about places.
  - `step` is refused: only steps of a workflow run where another step ran.
- **How busy each node is** can be read without a question: `nodes.Service.Readings(window)` by node id, and in `core/api` `s.readings(window)` with the server's own machine. A `nodematch.Reading` has `RAM`, `Swap`, `CPU`, `Disk`, `DiskIO` and `Network`, each a `Measure` with `Known` and `Why`. The caller chooses the window, up to an hour. Reports are kept for the longest one that was asked for, so a longer one than before fills up from then on.
- **Rights.** For an environment, with the right to edit it, the answer names machines and reasons as Why here? does. Without one it is for who may see the Nodes page.

## 5. Workflows (D515)

```ts
await step.run("encode", { on: "auto", required: [{ type: "gpu", status: "available" }], prefers: ["ramFree"] }, encode);
await step.run("upload", { on: { step: "encode" } }, upload);     // where its files are
await step.run("clear", { on: "each" }, clearCache);              // one result per node
await step.run("legacy", { on: "berlin-1" }, legacy);
```

The same in Python and Go.

- **`on`**: `"auto"`, a node, a region, a label, `{ step }` or `"each"`. Giving `required` or `prefers` alone means `auto`. Without any of it, everything is as now.
- **The service has to run there** (owner). Kild starts no replica for a step. If no node it may use has one, the step fails at once: "api isn't on berlin-1. Add it under Replicas."
- A sleeping replica is woken. An old version that is kept for its runs wakes on the node the step needs.
- **No free machine:** the step waits for `wait`, and the run shows what it waits for. [Temporal warns](https://docs.temporal.io/design-patterns/worker-specific-taskqueue) that such a step otherwise waits for good.
- **A node dies during a step:** the next try goes to another node, if `required` allows one.
- **`"each"`** gives `[{ node, result } | { node, error }]`. `enough: 2` ends it once two are done.
- **`step.spread(name, list, options, fn)`** gives each entry of a list to a node that is free, and the next one when it is done. For rendering frames or encoding files.
- Defaults for all steps of a workflow in its definition, so nobody repeats them.
- The timeline shows each step's node, and **Why here?** keeps what was decided.

In the protocol, a step gets a field `on`. An SDK that sends it does not do the step right away (rule 5), it names it and Kild asks the right replica. Older SDKs do not send it.

## 6. Crons (D516)

- **Any node** (now), **auto** with the same needs, **chosen nodes**, or **each node**.
- One row per run in the history, with the nodes inside. It failed if one of them did; a switch says "fine if one succeeds".
- Run now and Stop can pick nodes. Overlap counts per node. A node that is off is recorded as missed, and runs late only with `deploy.cron.starting_deadline`.

## 7. Volumes (D517)

**A volume belongs to one service on one node** (owner). More nodes need more volumes. So replicas on any node or in a region stay at one when there is a volume.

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
- Changing a node's value restarts the replicas there only.
- An image is built once for all nodes, so a value per node is not there during the build. The editor says so if the build uses that variable.
- Another service that refers to `${{api.KEY}}` gets the normal value. If there is none, the message says on which nodes it exists.
- `kild vars set KEY=… --node berlin-1`, and in the project file.

**Set by Kild:**

| Variable | |
|---|---|
| `KILD_NODE` | The node's name. New |
| `KILD_GENERIC_INTERNAL_ADDRESS` | `api.internal`, routed as chosen in part 3. New |
| `KILD_PRIVATE_DOMAIN` | Once some replica of the service belongs to a node: this replica's own name, `api-2.internal`. Else as now, `api.internal`, because it meant that before and a deployment must not change it |
| `KILD_NODE_LABELS`, `KILD_PEERS_ADDRESS` | The labels, and `all.api.internal`. New |

- `${{api.KILD_PRIVATE_DOMAIN}}` **in another service stays `api.internal`**, or every caller would be tied to one node.
- `RAILWAY_PRIVATE_DOMAIN` stays generic, as on Railway.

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
| A node that is called like a number, `all` or `any` | Refused for new nodes, the number wins |
| One node, or nodes switched off | Only the stepper is shown, and nothing changes |

## Not in it

- Functions and microVM services stay on the server.
- No data is synchronised between volumes.
- A Kubernetes cluster counts as one place. Inside it, the cluster chooses.
- Moving a running request or step to another machine.

## Order

| | Contains | Needs |
|---|---|---|
| A | Part 1: replicas and their places, the names and `KILD_*` variables, number 1 everywhere | |
| B | Part 4: the language, labels, the two new measurements | |
| C | Part 3: domains, router rules, private network | A, B |
| D | Part 7: volumes | A |
| E | Part 8: values per node, and part 2: the views | A |
| F | Parts 5 and 6: workflows in three languages, crons | A, B |

A and B start together, the rest after them side by side. Each one is reviewed and lands by itself.

## Sources

- Every node gets one, also later ones: [Docker Swarm's global services](https://docs.docker.com/engine/swarm/how-swarm-mode-works/services/)
- Hard and soft wishes: [Nomad's affinities](https://developer.hashicorp.com/nomad/docs/job-specification/affinity), which place the job even when no wish is met
- The nearest copy: [Fly.io's private network](https://fly.io/docs/networking/private-networking), [KEP-3015](https://www.kubernetes.dev/resources/keps/3015/)
- Old measurements and herds: [Marc Brooker](https://brooker.co.za/blog/2012/01/17/two-random/), [Mitzenmacher](https://www.eecs.harvard.edu/~michaelm/NEWWORK/postscripts/oldinfo-jver-submit.pdf)
- Steps on one machine: [Temporal](https://docs.temporal.io/design-patterns/worker-specific-taskqueue), [Windmill's tags](https://www.windmill.dev/docs/core_concepts/worker_groups)
- Rules over a balancer: [Cloudflare](https://developers.cloudflare.com/load-balancing/additional-options/load-balancing-rules/create-rules/index.md)
