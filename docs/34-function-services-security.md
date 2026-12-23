# Function tokens and SQL over HTTP: security

Decision D358 ([01-decisions.md](01-decisions.md)), built 2026-12-22. How it works for people who use it is in [10-functions-sandboxes-ai.md](10-functions-sandboxes-ai.md#kilds-services-from-a-function-d358) and in the guide. This page is for whoever decides about `dataapi.sql.enabled`: what the two parts protect, how they were attacked, what was found, and what stays open.

**The switch is off, and stays off until the owner has read this page** (Q11 of [33-p4-build.md](33-p4-build.md)). Function tokens are always on: they give a function what the lines on the canvas say, over HTTP, in place of addresses and tokens in its variables.

Two reviews were done on 2026-12-22, by agents that had not written the code: one of the whole change, and one that got the attack list and tried to break it. What they found and what became of it is under [The review](#the-review). No person has reviewed it. The attack list passed on real databases on 2026-12-22 (Postgres 13 and 19, MySQL 8.4 and MariaDB 11.4, CI's job `sql`, which every change must pass now).

## What is protected from whom

| Who | Has | Must not |
|---|---|---|
| A function's own code, also a hostile dependency in it | Its token, its variables, `http://kild.internal` | Reach a resource it has no line to, learn that one exists, keep a right after its line is gone, reach the rest of Kild's API or this server's other ports |
| A visitor who controls what a function asks for (its input ends up in a URL or a statement) | The function as a proxy | Get the token along with an answer; turn a value into a statement |
| The author of a pull request from a fork | Code that runs in a preview | Have any token |
| Another project on the same server | Functions of its own | Use a token, a role, an error or a timing of this one |
| Someone who reads logs, traces or the dashboard | Those | Find a token there |
| A function with SQL | The rows of the application's tables | Become the owner or a superuser, run programs, read files of the database server, see another function's session, hold a lock or a connection for longer than its request |

## Function tokens: attacks and tests

| Attack | What stops it | Test |
|---|---|---|
| Reading another resource by its name or id | Only what the function's variables refer to is looked at. The answer has the same words whether the resource exists or not | `TestFunctionTokenScope`, `TestFunctionToken` |
| A line that was removed | Rights are read at each request; an open one is cut within `functions.token.recheck` | `TestEdgeRemovedRevokes`, `TestFunctionRequestCut` |
| Another environment's or project's token, an edited one, one from another Kild | The signature is over the function's id with a key per environment, compared in constant time | `TestFunctionToken` |
| A function's token, passed on or stolen, used by another function on the same server | The runner says with each request which function sends it, in place of whatever the function wrote there, and proves with a key that it is the runner. A token counts only for its own function | `TestFunctionToken`, `TestFunctionTokenScope`, `tests/data_api.rs` |
| An old token | It ends (`functions.token.ttl`), and is good only through the runner until then | `TestFunctionToken`, `TestTokenRenewal` |
| A token that leaked, used from anywhere else | It counts only on the loopback port the runner passes requests to, which answers nobody without the runner's key: at least 128 random bits, new at each start of Kild, compared in constant time | `TestFunctionToken`, `TestFunctionTokenScope`, `TestFunctionDataAccess` |
| The admin API, the dashboard, metadata addresses, other ports of the server, by name, redirect, a path with `..` or another spelling of the host | The runner routes one host name and one path prefix to one port, which has the data API's routes only; a path that is not clean is refused | `TestFunctionDataAccess`, and `tests/data_api.rs` in `tools/f-wasm` |
| A visitor's URL that the function fetches | The runner never adds the token to a request of the function (why AWS made IMDSv2) | `tests/data_api.rs` |
| A store's or a database's address in a function's variable, to send its token elsewhere (Spin's interfaces, D367, where the runner makes the request) | Of the address only a path under `/v1/data/kv/`, or a database's name, is used, with letters, digits, `_` and `-`. The host is fixed in the program | `tests/spin.rs`, `a_store_is_a_path_in_the_data_api_and_nothing_else` |
| A preview from a fork | No token is made, one from before is refused, and an environment that cannot be read counts as a fork | `TestForkNoToken` |
| Tokens in logs, errors, events, spans, test answers, API answers, files on disk | Masked where they enter Kild, and the runner never cuts one in two at the limit of a line, where the halves would pass the mask; handed to the runner in a call of their own and never in the manifest that it keeps on disk | `TestTokenMasked`, `TestMask`, `TestFunctionTokenScope`, `TestFunctionDataAccess`, `a_token_is_never_cut_in_two` |
| One environment that cannot be read, or one odd address of a project, to stop the tokens of everybody on the runner | Each function's token is made by itself; one that fails is skipped and logged | `TestTokenOthersGoOn` |
| A runner process that is replaced or restarted | It asks for nothing; the reconciler notices that it has no tokens and gives new ones | `TestTokenRenewal` |

## SQL over HTTP: attacks and tests

Every attack below is tried twice against real databases: over HTTP, and in a session as the function's role, past Kild's own checks. So the role's rights hold even if the word list has a hole. These tests need `just test-sql` (Docker; Postgres 13 and 19, MySQL 8.4, MariaDB 11.4) and run in the CI job `sql`. The scanner, the limits, the encoders and the errors also have tests that need no server.

| Attack | What stops it | Test |
|---|---|---|
| Two statements in one string, also behind comments, quotes, dollar quotes, `\r`, zero bytes, nested comments | A scanner that knows each database's quoting, then the protocol itself: the extended protocol of Postgres and prepared statements of MySQL take one | `TestSqlOneStatement`, `TestCheckRefuses`, a fuzz test |
| `COMMIT` or `ROLLBACK` inside a batch | Only statements that read or change rows are passed on | `TestCheckRefuses`, `TestSqlBatchRollback` |
| A value that becomes SQL | Parameters are bound, never written into the text | `TestSqlTypes`, `TestPostgresWire` |
| `COPY ... PROGRAM`, `COPY` to and from files | The first word, and the role is in no `pg_*` role | `TestSqlRights` |
| `SET ROLE`, `SET SESSION AUTHORIZATION`, `RESET ROLE`, `set_config('role', ...)` | Kild logs in as the function's role. Nothing was switched, so there is nothing to switch back to | `TestSqlRights` |
| Reading files (`pg_read_file`, `lo_import`, `LOAD DATA`, `load_file`), writing them (`lo_export`, `INTO OUTFILE`) | The role's rights; MySQL's have no `FILE` | `TestSqlRights` |
| Large objects, `pg_authid`, `pg_user_mapping`, `mysql.user` | The role's rights | `TestSqlRights` |
| dblink, foreign tables and servers | No rights on servers, mappings and foreign tables. dblink itself see below | `TestSqlRights` |
| A view that shows a table elsewhere | Only views that read with the caller's rights (`security_invoker`, from Postgres 15 on) are granted; no other view and no materialized one | `TestSqlRights`, `TestSqlRepairs` |
| Running a statement through `EXPLAIN`: `ANALYZE`, also as a quoted option, or `CREATE TABLE AS` and `EXECUTE` behind it | Only an `EXPLAIN` that explains is passed on | `TestCheckRefuses` |
| Creating tables, functions, triggers, schemas, users; changing roles | The role owns nothing and may create nothing | `TestSqlRights`, `TestSqlRepairs` |
| A statement that runs for ever or holds a lock | Kild's own clock ends it in the database, also when the statement switched off the database's limit | `TestSqlCancel` |
| The client leaves | The statement is cancelled in the database | `TestSqlCancel` |
| Session state for the next request: temporary tables, `set_config`, advisory locks, cursors, user variables | Postgres sessions are reset and thrown away when that fails; MySQL gets a session per request | `TestSqlLeavesNothing` |
| An error that carries another row's data, an address or a password | The database's `DETAIL` and context are left out. Its message and `HINT` are passed on: they are about the statement. What failed before the statement ran gets Kild's own words, and the reason goes to Kild's log | `TestSqlSaysNoMore`, `TestSqlErrors`, `TestSqlWakes` |
| A result without end | Rows and bytes are counted while they arrive. Over the limit: an error status, `truncated`, and nothing the statement changed is kept | `TestSqlResultLimit` |
| Filling Kild's memory with many requests at once, or with answers that nobody reads | A function has `dataapi.sql.connections` places per database. A request takes one before its body is read and keeps it until its answer is written, and an answer that is not read is given up after `dataapi.sql.timeout` and `.cancel_grace` | `TestSqlBusy`, `TestSqlUnread` |
| A container that only calls itself Postgres, to get a password in clear or to announce a message of a gigabyte | Kild gives no password in clear and takes no message larger than the answer may be | none: read, not tested |
| Two functions on one database | A role each. Neither sees the other's statements or can end its session | `TestSqlFunctionsApart` |
| A role that changed its own password or was given more | A login that fails puts it back at once; otherwise it is put back, and connections are renewed, every `dataapi.sql.grant_interval` | `TestSqlRepairs`, `TestSqlRoleAgain` |
| A line that was removed | Refused at the data API at once. The role and its sessions are dropped at the next reconcile while the database runs, later when it sleeps | `TestSqlRevoke` |

## The shared compile cache

Compiled code is native code. Wasmtime checks that it fits, not that it is honest, and says so in the documentation of `deserialize`; runwasi had exactly this hole (GHSA-cc25-vq59-rcjx: compiled layers taken from an image without proof of who made them). How the cache works is in [10](10-functions-sandboxes-ai.md#a-shared-compile-cache-d367).

| Attack | What stops it | Test |
|---|---|---|
| A project uploads a `.cwasm`, or puts compiled code where the cache is looked for | An upload is a component or refused. Nothing a project sends is ever signed; the cache is written by the core only, in a directory of Kild's user | `TestCompileForOthers`, `compiled_code_that_is_not_right_is_never_run` |
| The file is changed on the disk, on the server or at a runner | The signature is checked over the bytes in memory that are loaded, not over a file that could change in between. A file that does not fit is deleted and the component compiled again | `TestSharedCacheTampered`, `TestSharedCacheOnRunner`, `compiled_code_that_is_not_right_is_never_run` |
| Real code of one component, handed out as another's, or for another processor or version | The signature covers the component's digest and the target. The runner compares the target with its own, and Wasmtime checks its own header after that | `TestSharedCacheCpuFeatures`, `compiled_code_that_is_not_right_is_never_run` |
| A node that was taken over sends code for everybody | A runner on another machine is never asked to compile, and runners have no call that offers code | `TestSharedCacheTrustsOwnRunnerOnly` |
| A package that calls itself a runner answers with code of its own | Only the built-in `f/wasm` is asked, and no package can have a built-in id | `TestSharedCacheTrustsOwnRunnerOnly` |
| A function that broke out of the runner changes a component before it is compiled for others | The component's bytes are hashed again right before, and the compiler runs in a new process | `TestCompileForOthers` |
| A component that makes the compiler run for ever or take all memory | A time limit, a memory limit (`compileMemoryBytes` of the runner) and few threads. The runner then compiles for itself, under its own limits | `TestCompileForOthers`, `TestSharedCacheFails` |

What stays: a component that breaks Cranelift itself, so that the compiler writes code of the attacker's choice, gets that code signed. It would have run in every runner that compiles this component anyway. The key is derived from `functions.trigger.token_key`: who has that key, or Kild's own memory, can sign.

## What stays open

Known and not closed. Turning the switch on accepts these.

1. **All tables of the schemas.** A function with a line to a database reads and changes every table in `dataapi.sql.schemas` (`public`). There is no right per table. Put what functions may not see into another schema.
2. **The catalog is readable.** Names of tables, columns and roles, and the text of functions, as for every role of Postgres.
3. **What PUBLIC may, the role may.** Postgres lets everybody run a new function, and extensions bring more. What to look for, and how to close it:
   - `dblink`: a statement opens connections from the database's place in the network, past the function's egress rules. It gets no login with that, so it needs an open server or a password it knows. Do not install it in a database that functions use.
   - Functions of your own with `SECURITY DEFINER` run with their owner's rights: `REVOKE EXECUTE ON FUNCTION name(arguments) FROM PUBLIC`.
   - `pg_notify` reaches whoever listens, and advisory locks (`pg_advisory_lock`) can be held as long as a request lasts, if your application uses them: `REVOKE EXECUTE ON FUNCTION pg_notify(text, text) FROM PUBLIC`, and the same for the lock functions.
4. **Rights are checked on the table that is named.** Rows of a partition or a child table elsewhere are reachable through their parent in a granted schema, also when the partition is a foreign table on another server. Put such a parent into another schema.
5. **Rights taken away by hand come back** at the next repair (`dataapi.sql.grant_interval`). Use another schema instead of `REVOKE`. What was given by hand goes at the same time, except roles in MySQL and MariaDB (`GRANT role TO ...`), which stay; it takes an administrator of the database to give one.
6. **Postgres before 15** lets every role create objects in `public`. Kild writes a warning with the `REVOKE` into its own log, once for each database while it runs, and does not change it.
7. **Kild needs the database's administrator**: a superuser in Postgres (what the images make), root in MySQL and MariaDB. Its password is a variable of the database and stays in Kild.
8. **A role that owns something is not dropped** when its line goes. It is locked out, and the log says what it owns.
9. **Turning the switch off** refuses every request at once. The roles stay in the databases until their line goes; nobody but Kild has their passwords, which are computed and stored nowhere.
10. **`pg_dump` writes the grants.** Restoring such a file on a server without those roles prints errors for the `GRANT` lines. `--no-privileges` leaves them out.
11. **Load.** One request can take a few times `dataapi.sql.max_bytes` in Kild's memory for its answer (10 MiB) and some 35 times the size of its body for the parameters in it (1 MiB, `dataapi.body.max_bytes`), and its statement uses the database's processor for up to `dataapi.sql.timeout`. A function has at most `dataapi.sql.connections` (5) of them at work in one database, so with the defaults it can hold some 300 MB there. There is no limit over all functions together. `dataapi.rate` limits how many come a second.
12. **A counter that was moved stays moved.** Postgres does not take `nextval` back when a transaction is undone, so a function can make gaps in the numbers of a table, or use up a small sequence.
13. **A line gives the rights of the line, whatever is in the variable.** `${{ assets.BUCKET }}` is only a name, and still the function's token reads and writes that bucket from then on. The narrower rights are those of `KV_READ_TOKEN` and `QUEUE_PUBLISH_TOKEN`.
14. **Function tokens are masked in plain text only.** A function that prints its token encoded, or sends it somewhere itself, gives it away. Only the function it was made for can use it.
15. **A made-up token tells whether an id exists.** The data API answers a token with a wrong signature differently when the resource in it is gone. Ids are random and open nothing. Resource tokens (D207) have had this from the start.
16. **Every function on a server shares one process** (D123). Code that escaped WebAssembly could read the other functions' tokens and the runner's key, as it could their variables.
17. **Passwords in a database's own log.** MariaDB with its general log or an audit plugin on may write down the statement that makes a function's user, password included. This was not checked. Postgres gets a hash.

## The review

Findings of the security review, worst first, and what was done about each.

| # | Finding | Outcome |
|---|---|---|
| 1 | High. A function's token worked in every function on the server, also of another project: the port asked only whether a request came through it. One that leaked could be used by any other project's function until it ended | Fixed: the runner proves itself with a key and says which function asks |
| 2 | High with SQL on. Answers that nobody reads, and requests waiting with their body already in memory, could take gigabytes in Kild | Fixed: a place is taken before the body is read and kept until the answer is written, with an end |
| 3 | Medium. Any reference gives full rights, also one that holds only a name | Kept. A line is what gives access (D358), and the canvas shows it. Point 13 above says so; this page said otherwise before |
| 4 | Medium. Kild granted views, which read with their owner's rights, so a table moved to another schema to hide it stayed visible through one | Fixed: only `security_invoker` views |
| 5 | Low to medium. A container that calls itself Postgres could make Kild reserve 1 GB for one message | Fixed |
| 6 | Low. The limit on a log line could cut a token in two, and the halves passed the mask | Fixed in the runner |
| 7 | Low. `EXPLAIN ("analyze") ...` ran the statement | Fixed. The role's rights held |
| 8 | Low. What somebody granted to a function's role stayed until Kild restarted | Fixed for Postgres, and for rights in MySQL; roles in MySQL see point 5 |
| 9 | Low. One environment that could not be read, or one project with an unusable public address, stopped new tokens for all functions of the runner | Fixed |
| 10 | Low. A database that Kild set to read-only for its storage quota refused functions altogether, or let an old connection go on writing | Fixed: reading works, and writing ends within `dataapi.sql.grant_interval` |
| 11 | Low. This page said that `HINT` is left out, and it is passed on | Kept, page corrected: it is as safe as the message, which has the same author, and often says how to fix the statement |
| 12 | Low. A made-up token tells whether an id exists | Accepted, point 15 |
| 13 | Low. Sequences, `SECURITY DEFINER` functions, foreign partitions, `pg_notify` and advisory locks were missing here | Written down, points 3, 4 and 12 |

Suspected and not proven, closed all the same: the reason why a sleeping database did not wake was passed to the function as it was, and a server could ask Kild for the password in clear. The review of correctness found one more of weight: an upload to a bucket without a length that broke off was kept as a whole object. It is refused now, for the dashboard's uploads too (`TestFunctionDataAccess`).

Tried without success: mixing up resource and function tokens, paths and spellings of the host that leave the data API, smuggling a second request, redirects, code in the snippets through a resource's name, a second statement by changing how the server reads quotes, `query_to_xml`, `dblink` to the database's own trusted address, ending another role's session.
