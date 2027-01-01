# Kild: rules for all development

The plan is in `docs/` (start at `docs/README.md`; UI look is `docs/18-ui-design.md`). Tracking is the Linear project Kild (team OXU, milestones P0–P4b). These rules are the owner's and apply to every agent, subagent and delegate: pass them on in full.

## Product feel
- When you see a chance to build something nice, build it. Add as much quality of life as possible.
- The UI feels made by Apple: playful but compact and professional; magical and addicting to use.
- Every microinteraction is animated. Use spring/bouncy animations. No layout shift.
- Context menus carry the primary and fastest actions on every surface. Everything is also reachable without them.
- Dangerous actions require confirmation.
- Every error message explains what happened, why, and how to fix it (the exact command or setting). Think through edge cases up front, installers and setup above all: missing dependencies, wrong OS or architecture, no root, ports in use, no internet, low disk or memory, reruns and half-finished runs.
- Easy to use AND very configurable: whenever you are about to hard-code a value (timeout, limit, colour, interval, size, default), make it a config entry in the config system instead.

## Research before designing
Before designing anything, look online for proven, studied methods for that thing (for a context menu: compact context-menu references, QoL improvements, research, the submenu "safe triangle" and why it works…). Cite what you used in the PR or commit message.

## Skills to follow
Local copies are in `.claude/skills/<name>/` (SKILL.md plus its reference files). Read the relevant ones before UI or React work. Sources:
- https://www.skills.sh/emilkowalski/skills/emil-design-eng
- https://www.skills.sh/emilkowalski/skills/animate
- https://www.skills.sh/emilkowalski/skills/animation-performance
- https://www.skills.sh/emilkowalski/skills/fix-layout-shift
- https://www.skills.sh/mattpocock/skills/prototype
- https://www.skills.sh/anthropics/skills/frontend-design
- https://www.skills.sh/vercel-labs/agent-skills/vercel-react-best-practices

## Loading indicators (from loading.dev)
| Situation | Spinner |
|---|---|
| Building | https://loading.dev/spinners/classic |
| Waiting on network (on a button, only once the request takes over 300 ms) | https://loading.dev/spinners/fill |
| Fetching logs | https://loading.dev/spinners/scan |
| Reconnecting to the socket | https://loading.dev/spinners/atom |
| Booting a sandbox | https://loading.dev/spinners/trace |
| The assistant thinking (with a shimmering "Thinking" beside it) | https://loading.dev/spinners/stencil |
| The assistant starting a tool that stages changes (for `ui.assistant.tool_spinner_duration`, flipping like a trapdoor) | https://loading.dev/spinners/beacon |
| The assistant starting a list tool | https://loading.dev/spinners/lenticular |
| The assistant starting a variables tool | https://loading.dev/spinners/vault |
| The assistant starting a logs tool | https://loading.dev/spinners/knot |
| The assistant starting a metrics tool | https://loading.dev/spinners/lockstep |

## Server
- Stability first, then modularity, then performance.
- One WebSocket endpoint carries all live data, encoded in a binary format (protobuf), with publish/subscribe so a client only receives the events it subscribed to.
- Every feature is reachable through a documented API with auth tokens, so apps can use it too. Most live data is also available as HTTP streams.
- Data fetching is optimised: few database queries per request, no N+1.

## UI
- Built for speed, ease of use, QoL and stability.

## Process
- Work in parallel with subagents where the work is independent. Avoid branches and worktrees unless needed.
- Tests are written by the fresh review agent, not by the builder. A job too small for a review agent gets no tests. No useless ones: no tables of inputs and outputs for a small parser or formatter, no field-by-field encoding, no exact wording of messages, no list compared with its own copy. A test earns its place where a mistake would be expensive and easy to make: races, crashes and restarts, lost data, rights, two machines, order of events. Never delete a test that has failed before.
- Bombadil (`web/bombadil`) explores the web app by itself in the background: start it with `just bombadil-watch`, read what it found in `.cache/bombadil/FOUND.txt` (`just bombadil-status`), and see docs/14 for how. There is no Playwright for the web app.
- Don't be afraid to ask the owner.
