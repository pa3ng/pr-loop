# Mistakes

One file per mistake the loop made, named `YYYY-MM-DD-short-slug.md`:

```
## What happened
The PR, the state the loop put it in, and the action it took (or failed to take).

## Why
Which rule produced it. Quote the line from ~/github.com/pa3ng/firstmate/state/pr-loop/actions.log.

## Rule change
The rule that changed, the commit, and the test that now covers it.
```

Read these before changing a rule, so a fix for one mistake does not bring back an older one.
