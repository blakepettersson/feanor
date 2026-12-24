---
name: review-loop
description: Run /code-review repeatedly, applying its fixes each round, until a round finds nothing new or the round limit (default 5) is reached. Use when the user asks to review "until it converges", "in a loop", or "until clean".
argument-hint: "[low|medium|high|xhigh] [--rounds N] [target]"
---

# Review loop

Repeat `/code-review --fix` on the same change until it stops finding anything new.

## Arguments

- **Level**: the first word if it is `low`, `medium`, `high` or `xhigh`; default `medium`. Never use `max` or `ultra` unless the user typed it: those start many reviewers and are billed heavily, five rounds over.
- **`--rounds N`**: the round limit, default 5.
- **Target**: anything else (a PR number, branch or path) is passed through to `/code-review`. Default: the current diff.

## Each round

Before round 1, run `git add -N` on untracked files that belong to the change: `/code-review` reviews `git diff`, which leaves out untracked files.

1. Invoke the `code-review` skill with `<level> --fix <target>`.
   - **Rounds 1 and 2** review the whole target.
   - **From round 3**, review only what the previous round changed: the full review has already run twice, and re-reading everything turns each round's fixes into fresh surface, so the loop never settles. Before each round, snapshot the working tree as a tree object through a throwaway index, which leaves the real index and working tree alone and includes new files: `idx=$(mktemp) && cp "$(git rev-parse --git-path index)" "$idx" && GIT_INDEX_FILE="$idx" git add -A && GIT_INDEX_FILE="$idx" git write-tree; rm -f "$idx"`. (`git stash create` refuses when files are marked intent-to-add.) After the round, `git diff --name-only <snapshot>` lists what it touched. Pass those paths as the next round's target, and say in the args that only the changes since `<snapshot>` are in scope. If a round changed nothing, the loop has converged.
2. Run the project's checks (for this repo: `make lint` and `make test`, plus `make test-e2e` when the change touches what AGENTS.md says needs it). A fix that breaks a check is that round's problem: repair it before the next round, and say so in the summary.
3. Record every finding in a ledger: round, file:line, one-line claim, outcome (`fixed`, `skipped` + why, or `pre-existing`).
   - Skip a finding, and say why, when it is wrong, conflicts with AGENTS.md or a decision already made, or would widen the change beyond its purpose.
   - Pre-existing bugs go in the ledger, but are not fixed without asking.
   - Don't take the reviewer's skips on trust. If it skips something the project's own rules require (AGENTS.md's "After changing X, also do Y" table, its comment rules), apply it yourself.

## Stopping

- **Converged**: a round reports no findings, or only findings already in the ledger as skipped or pre-existing (the reviewer re-raising a rejected point is not new).
- **Limit reached**: stop after the last round even if findings remain, and list them.
- **Oscillating**: if a round undoes an earlier round's fix, stop and ask the user which way to go.

## Report

End with a short table, one row per round (findings, fixed, skipped), then the skipped and remaining findings with reasons, and the check results. Do not commit; ask the user.
