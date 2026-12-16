# pr-loop

Keeps open PRs moving without an agent in the loop. Every five minutes, plain
Go code takes a snapshot of every open PR, puts each in exactly one state,
picks at most one next action, and checks a ledger so it never acts twice on
the same commit. An agent runs only when a PR needs work. Firstmate spawns
that agent, and for a fix it resumes the session that built the PR.

```
 launchd (every 5 min)
        │
        ▼
 ┌──────────────────┐   gh GraphQL   ┌────────────────────────────────────┐
 │ pr-loop tick     │───────────────▶│ open PRs: mine, plus PRs where I am │
 │ snapshot →       │                │ personally requested or my review   │
 │ classify →       │                │ went stale                          │
 │ answers →        │                └────────────────────────────────────┘
 │ decide (≤1/PR) → │──▶ ledger.json   (state/pr-loop/, what was done per commit)
 │ act              │──▶ actions.log   (one line per action, for mistakes/)
 └───┬──────┬───────┘──▶ data/pr-desk.md (numbered questions + one line per PR)
     │      │
     │      └─ GitHub: re-run failed jobs, nudge comments, auto-merge after your answer
     ▼
 requests ──▶ state/pr-loop.check.sh ──▶ firstmate watcher wakes firstmate
              ("pr-loop: 2 requests")     firstmate: pr-loop requests → brief → spawn
                                          → pr-loop claim/finish
```

Paths are under the firstmate home (`fmHome`).

## Requirements

pr-loop is not standalone. It decides what to do; something else does it.

- [firstmate](https://github.com/pa3ng/firstmate) consumes its requests
  (`requests`, `claim`, `finish`) and relays the desk.
- The `gh` CLI, logged in.
- macOS: `make install` schedules the tick with launchd.

## States and actions

Your PRs, in precedence order:

| State | Action |
|---|---|
| `conflict` | rebase request, routed to the builder session |
| `ci-red` | re-run the failed Actions jobs once per commit, then a fix-ci request |
| `needs-replies` | replies request: pr-polish fixes, reply drafts for your sign-off |
| `ci-running`, `merge-unknown` | wait |
| `draft` | wait; you mark it ready |
| `ready-to-merge` | desk question by risk: 1) merge 2) hold |
| `awaiting-review` | nudge |

Other people's PRs: `review-open` (you are personally requested, or new
commits landed after a review of yours that was not an approval) sends a review request (L0: the reviewer
writes a local report and posts nothing). `review-draft`, `review-idle` and
`review-bot` wait. A PR by a bot author listed in `reviewBotAuthors` skips `review-bot` and is
classified like a human-authored one.

Guards on fixes:
- Fixes go only to PRs with an `agent-trace` footer (`fixes.requireTrace`).
- One request per PR at a time; a push ends it.
- At most `fixes.maxPerPR` fix requests per PR, then a desk question.

Nudges:
- Sent after 4h without a human review, tagging only humans who haven't approved and whose turn it is.
- At most two per PR, three days apart, then a desk question.
- Working hours only.
- Wording rotates, and nudges carry no sign-off line.

A merge answer is re-checked against a fresh snapshot. If the PR went red or
moved since you answered, the loop holds the merge and says why on the desk.

## Commands

```
pr-loop tick                         one pass (launchd)
pr-loop desk [--ack]                 print the desk; --ack marks questions relayed
pr-loop answer <q> <option> [note]   a note wins over the option and goes to firstmate
pr-loop answer <q> <note...>
pr-loop pending                      firstmate watcher hook
pr-loop requests                     open requests (JSON); skips merged/closed PRs
pr-loop claim <request> <task-id>    refuses a merged/closed PR
pr-loop skip <request> <reason>
pr-loop finish <request>
```

## Setup

```
cp config.example.yaml ~/.config/pr-loop/config.yaml   # starts in observe mode
make install                                           # go install + launchd agent
tail -f ~/Library/Logs/pr-loop.log
```

Run observe mode for a while and compare the desk with reality. Then set
`mode: act`. Act mode installs `state/pr-loop.check.sh`, so firstmate's
watcher wakes on requests and new questions. The watcher must be armed for
that to happen.

Fixes rely on a traceability footer that the builder agent leaves at the end
of the PR body, as an HTML comment:

```
<!-- agent-trace
session: <claude session UUID>
task: <firstmate task ID>
risk: low|medium|high
risk-reason: <one line>
-->
```

Session pinning comes from the firstmate fork (`fm-brief.sh --pr-fix`,
`fm-session-lib.sh`).

When the loop gets something wrong, add a file to `mistakes/`.

### Infinitary inbox (optional)

Set `infinitary:` to the full path of `infinitary-axi` and, in act mode, each
tick sends one `infinitary-axi note --source pr-loop --request-id <id>` per open
request and per pending desk question. The id is stable, so Infinitary records a
repeat once and a tick that fails to send retries on the next. Pull requests on
`inf/` branches are skipped, except review requests: Infinitary already follows your own pull requests on those, but not someone else's. Entries
written before the ledger recorded branches have none, so they are still noted.
The Infinitary command must be on in Infinitary's Settings, Integrations.
