# Share terminal (D402)

A guest gets a shell in a running service (or a sandbox) through one link. The same link opens in a browser and in
`kild join <link>`. Plain ssh is not offered to guests. This file is the contract: records, routes, settings, events,
and the threats with the test that pins each one.

## Words

- **Share**: the invite. It has an audience, a number of uses, a time in which it can be used, and the length of the
  sessions it gives.
- **Share token** (`kild_tsh_…`): in the link, after `#`. Turning it into a session costs one use.
- **Guest session**: one shell opened through a share. Its **session token** (`kild_tgs_…`) opens the terminal socket of
  that session and nothing else.

Both tokens are `domain.NewSecret` tokens (32 random characters, about 190 bits, with a checksum). The auth layer knows
neither type, so as a bearer token or a cookie they are refused everywhere. Only SHA-256 hashes are stored. A record's
id comes from its hash, so a lookup is one read by primary key.

## Records (`core/termshare`)

| Kind | Scope | Holds |
|---|---|---|
| `terminal.share` | environment | resource, audience (`everyone`, `workspace`), max uses, uses, expires at, session seconds, replica, label, maker and the id of the API token they used, revoked at and by, hash |
| `terminal.guest` | environment | share, resource, who (user or guest), address, browser or CLI, started, ends, ended, reason, by whom, hash |

A share is `pending`, `used_up`, `expired` or `revoked`. Ended shares and sessions are kept for
`terminal.share.keep_ended`, so that somebody who holds a real token hears what happened to it.

Shells live in the memory of the Kild server, on whatever node the replica runs. A restart of Kild ends them all; the
records left open are closed with the reason `restarted` at the next start. An end that the database did not take is
saved with the next check.

Not every container backend ends a program when Kild leaves it: Docker, Podman and Kubernetes let it run on. So every
terminal has a `KILD_TERMINAL_ID` in its environment, and at its end Kild looks for the process with it in the container
and sends SIGHUP, then SIGKILL (`core/terminal/hangup.go`). What was put under `nohup`, `setsid` or `tmux` lives on, as on
any terminal. After a crash of Kild, or on a machine that is out of reach at that moment, the shell stays until its
container restarts; nobody can get back into it.

## Routes

| Route | Who | What |
|---|---|---|
| `POST /v1/resources/{id}/terminal-shares` | may open a shell there | make a share; the only answer with the token |
| `GET /v1/environments/{id}/terminal-shares` | same | shares, sessions and what is allowed here (`resource`, `ended`) |
| `DELETE /v1/terminal-shares/{id}` | same | revoke; `keepSessions=true` lets running sessions go on |
| `DELETE /v1/terminal-shares/sessions/{id}` | same | end a session |
| `POST /v1/terminal-shares/sessions/{id}/claim` | same | take a session over: it becomes an ordinary shell of the caller |
| `POST /v1/terminal-guest/look` | the token | what the link opens; costs no use |
| `POST /v1/terminal-guest/join` | the token | costs a use, starts the shell, answers the session token |
| `GET /v1/terminal-guest/socket` | the session token | the terminal socket; the token is the first message, never in the address |

The socket speaks the protocol of `GET /v1/resources/{id}/shell`. New, and optional for older clients: the client's first
message `{"type":"auth","token","offset","cols","rows"}`; `endsMs` and `warnMs` in `session`; `title`, `detail` and `by`
in `exit`.

Why a session ended: `exited`, `closed` (the guest left), `idle`, `detached` (gone for longer than the reconnect grace),
`max_duration`, `time_up`, `revoked`, `ended` (by somebody of the team), `claimed`, `shell_off`, `share_off`,
`everyone_off`, `maker_lost_access`, `token_ended` (the API token the link was made with), `guest_lost_access`,
`service_gone`, `redeployed`, `stopped`, `restarted`, `error: …`.

## Settings

`terminal.share.enabled`, `.everyone`, `.default_audience`, `.default_uses`, `.max_uses`, `.default_lifetime`,
`.max_lifetime`, `.default_session_lifetime`, `.max_session_lifetime`, `.max_per_environment`, `.max_sessions`: instance,
workspace, project, environment. For the instance: `.rate.count`, `.rate.window`, `.check_interval`,
`.presence_interval`, `.prune_interval`, `.idle_after`, `.keep_ended`, `.auth_timeout`, `.warn_before`.
`terminal.enabled`, `terminal.idle_timeout`, `terminal.max_duration` and `terminal.reconnect_grace` count for guests too.
Quiet connections are kept open by `ui.terminal.ping_interval` in a browser and `cli.terminal.ping_interval` in the CLI.

## Events

- Live, on `env.<id>`: `terminal_share.updated` (the id only: everybody who reads the environment receives it).
- Notifications: `terminal_share.created`, `.used`, `.claimed`, `.revoked`, `.ended`, to the project's channels and
  webhooks, and to the maker's inbox when somebody else did it.
- Audit: `shell.share.created`, `.used`, `.claimed`, `.revoked`, `.ended`.

## Threats, and the test for each

| Threat | Answer | Test |
|---|---|---|
| The link leaks through logs, proxies or the Referer | the token is after `#`; the page sends no referrer and nothing to other hosts, also as `/Join` | `TestGuestPageHeaders`, `TestGuestPageInAnyCase`, `web join.test` |
| A chat preview or mail scanner opens the link | nothing is spent before the POST of a click | `TestLookSpendsNothing` |
| Replay of a used link | uses are counted in one transaction | `TestJoinOnceUnderRace` |
| Guessing a token | about 190 random bits, a limit of failures per address, one answer for all that is unknown | `TestUnknownTokensLookAlike`, `TestJoinRateLimit` |
| Somebody uses that limit to lock out all who share an address with them | tokens that do not exist count per address, a real link counts for itself, and running sessions are never limited | `TestStrangersLockNobodyOut` |
| Session fixation | the server makes the session token; nothing the client sends names a session | `TestJoinIgnoresClientTokens` |
| The session token used elsewhere in the API | the auth layer refuses its type | `TestGuestTokenOpensNothingElse` |
| An assistant that reads the guest's or the service's text makes or claims links | the routes are no tools for assistants | `TestOpToolCatalog` |
| Clickjacking | `frame-ancestors 'none'` on the page | `TestGuestPageHeaders` |
| Another site opens the socket | the Origin must be ours, and the token is not a cookie | `TestGuestSocketOrigin` |
| Escape sequences for the terminal of whoever claims | guest output passes an allow list; at a claim, questions to the terminal are taken out of the replay too | `TestGuestFilter`, `TestClaim` |
| Text in names and messages steers the terminal of whoever runs the CLI | control characters are taken out, and what a guest's program switched on is switched off at the end | `TestGuestLine`, `TestScreenRestored` |
| The guest types or reads on after a claim | only the attached client's input counts, also for a message that waited; a client that is behind gets nothing written after the claim, and ownership is checked when attaching | `TestHandOver`, `TestLateGuest`, `TestExitAfterFinishBetweenReads` |
| A session outlives its end: the program reads no input, the machine slept, the backend lets the shell run on | an end waits for no input; the clock on the wall counts, not a timer; the shell is hung up in its container | `TestStuckInput`, `TestGuestTimeByTheClock`, `TestHangUp`, `TestHangUpScript` |
| The maker or a member loses access in the middle, or an admin is demoted | checked every `terminal.share.check_interval` | `TestLostRightsEndSessions`, `TestDemotedAdminIsOut` |
| The API token a link was made with is revoked, expires or was rotated | the same check: the link and its sessions end. A sign-in of the CLI that renewed itself counts as the same | `TestLinkEndsWithItsToken`, `TestRenewedSignInStaysIn` |
| `terminal.enabled` or sharing is switched off | same check; a claim in between is refused | `TestSwitchedOffEndsSessions` |
| The replica is on another node | the shell goes through the node's backend like every other; its loss ends the session with a reason | `TestRedeployedIsExplained` |
| Limits are lowered after a link was made | a session gets the limits of now | `TestLoweredLimitsCount` |
| The place was removed | the link says so, and does not blame its maker | `TestGoneIsExplained` |
| Kild restarts | open records are closed as `restarted`; the guest's page says so | `TestRestartIsExplained` |
| An end cannot be saved | it is saved at the next check, so that no list shows a guest who is gone | `TestEndIsSavedLater` |
| The answer to a join is lost | the same browser may ask again with its attempt key and gets the same session. The link, the key and who is signed in (or nobody) must be the same | `TestJoinRetryCostsNothing`, `TestRetryIsForTheSameVisitor` |
| Too many guests | a limit of running sessions per environment, checked before a use is spent | `TestSessionLimit` |
| A guest connects again and again, so that every open list loads all the time | a list hears of the same guest once per `terminal.share.presence_interval` | `TestGuestsDoNotFloodTheLists` |
| A last command that was killed (137, 143) reads as a stopped service | the container is asked whether it still runs | `TestKilledCommandIsNoStop` |
