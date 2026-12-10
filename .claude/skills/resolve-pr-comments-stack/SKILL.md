---
name: resolve-pr-comments-stack
description: Resolve unresolved PR review comments across an entire Graphite (gt) stack of many PRs, bottom-up, in one working directory. Use when asked to "go through this stack and resolve comments", "clean up review comments across the whole stack", or given a list/range of PR numbers that form (or partially form) a gt stack. Distinct from the single-PR resolve-pr-comments skill, which this one uses as its per-branch inner loop.
allowed-tools: Read, Grep, Glob, Bash, Edit, Write, WebFetch, AskUserQuestion
---

# Resolve PR Comments — Stack

Systematically resolve unresolved review comments (CodeRabbit, Greptile, human reviewers)
across every branch in a Graphite stack, working bottom-up in a single checkout. Each
branch's fixes are committed into that branch via `gt modify` before moving to the next,
so the stack stays restacked and consistent throughout — no branch is left dirty, and no
branch is worked on out of dependency order. Nothing in this pass changes the user's tree
or branches without their say-so: every code edit and reply is approved per comment, and
every `gt modify` (or `gt restack`) is approved per branch, before it runs.

This is the stack-wide orchestration layer. The per-PR triage logic (fetch threads,
classify FIX/REPLY/SKIP, apply) is the same as the single-PR `resolve-pr-comments` skill;
this skill adds the ordering, persistence, and cross-branch judgment on top.

## When to reach for this vs. the single-PR skill

Use this skill when the target is a *stack* — a list of PR numbers with dependency order,
or "go through this whole thing". Use the plain `resolve-pr-comments` skill for a single,
standalone PR. A stack pass invokes the single-PR triage logic once per branch internally;
it does not require calling that skill separately.

## Step 0: Establish stack order and confirm working mode

Get the real dependency order, don't trust an externally supplied list blindly:

```bash
gt log --stack
```

Cross-reference against whatever PR list was given. Confirm with the user (`AskUserQuestion`)
only if genuinely ambiguous — e.g., the given list doesn't obviously map onto one contiguous
run of the stack, or ordering conflicts with what `gt log` shows. Otherwise proceed bottom-up
(base branches first): a later branch's design routinely supersedes an earlier one's, and
working bottom-up means each branch is fixed before its descendants are even touched.

Work **serially, in place, in one working directory** — checkout each branch in turn, never
use worktrees for this. Multi-branch work with a shared identity (this same PR-comment pass)
belongs in one checkout, not parallel worktrees.

## Step 1: Per-branch loop

For each branch, bottom-up:

```bash
git status --short                                       # must be empty - if not, stop and resolve first
gt checkout <branch>
gh pr view <number> --json number,title,url,headRefName   # confirm branch <-> PR mapping
```

Compare the checked-out branch name against the returned `headRefName` before doing
anything else — `--json number,title,url` alone doesn't expose branch metadata, so a
silent mismatch (wrong branch checked out for this PR number) would otherwise go
unnoticed until comments are posted against the wrong PR.

**On a mismatch, stop.** Do not fetch threads, do not apply a fix, and above all do not
post anything: every reply would land on the wrong PR, which is not something you can take
back. Report both names — the branch you are on and the `headRefName` the PR expects — and
ask the user which is correct before going any further.

Fetch unresolved review threads via GraphQL — the REST API does not expose resolved
status. `reviewThreads` returns at most 100 threads per request; paginate with
`pageInfo.hasNextPage`/`endCursor` (same cursor loop as the single-PR
`resolve-pr-comments` skill's Step 2) so a PR with more review activity than that
doesn't silently drop threads on later pages:

```bash
gh api graphql -f query='
{
  repository(owner: "OWNER", name: "REPO") {
    pullRequest(number: N) {
      reviewThreads(first: 100, after: AFTER_CURSOR_OR_NULL) {
        pageInfo { hasNextPage endCursor }
        nodes {
          isResolved
          comments(first: 1) { nodes { databaseId path body } }
        }
      }
    }
  }
}' | jq -r '.data.repository.pullRequest.reviewThreads.nodes[] | select(.isResolved == false) | "\(.comments.nodes[0].databaseId)|\(.comments.nodes[0].path)|\(.comments.nodes[0].body[0:200])"'
```

Repeat with the previous page's `endCursor` while `hasNextPage` is `true`.

For each unresolved comment, fetch the comment **and every existing reply in its
thread** — not just the single comment — before triaging:

```bash
gh api repos/OWNER/REPO/pulls/NUMBER/comments --paginate | jq '.[] | select(.id == ID or .in_reply_to_id == ID)'
```

A bare single-comment fetch misses a reply already posted (this session or a previous
one), which risks re-litigating an already-settled thread. Then triage:

- **FIX** — the finding is valid against current code. Drive it test-first (see
  **Every FIX is TDD** below), keep the change minimal, and run the relevant tests before
  moving on. No reply needed — silence plus the eventual push is the verification signal
  reviewers expect.
- **REPLY** — the comment is stale, a duplicate, already resolved by a **later** branch in
  this same stack (cite the PR number and what changed there), or **factually wrong**.
  CodeRabbit findings are not automatically correct: verify claims against actual code
  (grep the codebase, read the referenced schema/config) before accepting or declining a
  finding — declining with a cited, checked reason is a valid and expected outcome, not a
  failure to fix something. Post the reply immediately — it doesn't need to wait for a
  publish, since it's not claiming a code fix:

  ```bash
  gh api repos/OWNER/REPO/pulls/PR_NUMBER/comments/COMMENT_ID/replies \
    -X POST -f body='<your reply>'
  ```

  `COMMENT_ID` is the `databaseId` of the thread's **first** comment (the one the
  GraphQL query above returned) — GitHub rejects a reply addressed to another reply.
- **SKIP** — out of scope, or a pre-existing/unrelated issue (e.g. a schema-sync gap not
  touched by this PR). Don't scope-creep into fixing it; note it for the final summary
  instead.

**Before executing any FIX or REPLY, present the finding, your proposed action, and your
reasoning to the user and wait for their decision** (`AskUserQuestion` with FIX/REPLY/SKIP
options) — mirroring the single-PR `resolve-pr-comments` skill's Step 4 gate. Never apply
a code change or post a reply unprompted, even mid-pass across many PRs; the gate is
per-comment, not once per branch or once per stack.

### Fix the theme, not the point

A review comment names one case. The defect is usually a rule that several
places break, and a point fix leaves the siblings for the next review round:
the same reviewer comes back with the next member of the class, one push at a
time. So before proposing any FIX, find the theme and audit it.

1. **Name the theme in one sentence, as a rule the code should obey**, not as
   the reported symptom. "A destination's identity is what its writer uses",
   not "strip the prefix slash". If two or more open comments reduce to the
   same sentence, they are one theme: triage and fix them together.
2. **Check the theme against earlier rounds.** Read the resolved threads on the
   PR and on the rest of the stack. A second finding on one function, or one
   that is the consequence of a fix made in an earlier pass, means the earlier
   fix was a point fix. Say so plainly when presenting it.
3. **Enumerate every member of the class** across everything the stack changed,
   not only the file the comment sits on:

   ```bash
   git diff <trunk>...<stack tip> --stat          # what the stack touched
   ```

   Walk the siblings by construction: every caller of the function, every
   branch of the switch, every store or provider type, every field of the
   struct, every path that reaches the same state (single and batch, create
   and update, the excluded and the offloaded path). List each one as
   affected, not affected (with the line that proves it), or not reachable.
   Report the ones you checked and cleared too: a claimed sibling that turns
   out fine is a result, not something to drop silently.
4. **Present the theme, not the comment.** One row per theme: the rule, the
   findings it covers, the extra members the audit found, and the class fix.
   The per-comment gate still applies, asked once per theme with the comments
   it covers named in the question, and with "fix only the reported case" as
   an explicit option.
5. **Pin the class with a test that fails by name for a new member.** Use
   reflection or a schema walk when the class is "every field" or "every
   column". A table over the siblings is not enough on its own: a table of
   cases A and B still passes when a later branch adds case C. So check the
   table against an authoritative list of the class (the enum's values, the
   schema's fields, the switch's cases, the registered types) and fail when a
   member has no row. When no such list exists, say so and name the members
   the table covers. A point test for the reported case alone does not close
   a theme.
6. **Fix each member on the branch that owns it**, bottom-up. A theme often
   has members on a later branch (the sibling path the later PR added): fix
   those there, in the same pass, and say which branch got which member.

A theme audit is not license to widen scope. Members of the class are in;
unrelated cleanups found along the way are still a SKIP for the final summary.

When the audit finds the root cause below the stack (in the trunk), ask
whether the failure could happen before the stack:

- **Reachable before the stack**: a pre-existing defect. REPLY with the trunk
  file and line, and the path that reached it before. Do not smuggle the fix
  into the stack.
- **Newly reachable because of the stack** (a branch passes the trunk code a
  new input, calls it from a new path, or turns on a mode it never ran in):
  the stack introduced the observable regression. That is a FIX, on the
  branch that opened the path: guard or adapt there, or fix the trunk helper
  in that branch when that is the smaller and safer change. Present it like
  any other fix, and name the branch and the path it opened.

### Every FIX is TDD

Once the user approves a FIX, do not edit production code first. Every approved FIX runs
red → green, **including findings about comments and documentation**:

1. **Write the failing test first**, expressing the reviewer's scenario as concretely as
   the finding allows — the exact retry count, the exact tool type, the exact message
   shape. Prefer extending the harness the PR already added over inventing a new one.
   A finding about MCP behaviour gets its end-to-end case in the MCP harness, following
   `.claude/skills/mcp-harness/SKILL.md`, not in the provider harness. If the fix also
   changes how a provider converts tool definitions or tool calls, add a provider-harness
   case as well.
   A finding about semantic cache behaviour gets its case in the semantic cache wiring
   suite, following `.claude/skills/semantic-cache-wiring/SKILL.md`. A finding about
   routing behaviour gets its case in the routing harness, following
   `.claude/skills/routing-harness/SKILL.md`.
2. **Run it and confirm it is red for the right reason.** A test that fails on a compile
   error, a missing import, or an assertion earlier than the one under test has proved
   nothing. Read the failure message and check it names the behavior in the finding. If it
   turns out to be green already, the finding does not reproduce — that is a REPLY with
   evidence, not a FIX, so go back to the user with what you found.
3. **Then** make the production change, minimally.
4. **Run the tests again and confirm green**, then widen: the whole package, plus the
   packages that consume the thing you changed (a normalizer's callers, a provider's
   converters). A fix that greens its own test while reddening a sibling package is not
   done.

For a finding about a **comment or doc string**, the same discipline applies to the claim
underneath it: a stale comment almost always describes behavior something can assert, so
write that assertion. Correct the comment *and* pin what it now claims. Only when the
target genuinely cannot be executed — a README line, a prose-only doc — is a test
impossible; in that case say so explicitly in the final summary rather than silently
skipping the step.

State the red result and the green result in the response as you go. "Confirmed red at
line N for the expected reason, green after the change" is the evidence the user is
reading for; "added a test" is not.

If the code the fix touches cannot be exercised locally at all (an e2e harness needing
live providers, a CLI-driven matrix), say that plainly, run whatever static checking does
apply (`go vet`), and flag the gap in the final summary. Never present `go vet` alone as
though it were a passing test run.

### Committing the branch

Once every unresolved comment on this branch is triaged, every approved FIX is applied,
and the tests above are green:

```bash
go vet ./<affected packages>/...         # go build ./... can report a false success
go test ./<affected packages>/... -race  # -race for concurrency-sensitive changes
git status --short                       # must show only the files this branch's fixes touched
```

**Then stop and ask before amending.** `gt modify` rewrites the branch's tip commit and
restacks every descendant, which is the user's tree to change, not yours. Show them what is
about to go in (the `git status --short` output, a one-line summary of each fix, and the
test result), then ask with `AskUserQuestion`, once per branch, offering:

1. **Run `gt modify -a` now** (Recommended): you amend the tip, preserving its message, and
   move on to the next branch.
2. **I'll amend it myself**: do nothing to the tree. Wait for the user to say it is done,
   then confirm `git status --short` is empty before the next `gt checkout`. If it is not
   empty, ask again; never checkout over a dirty tree.
3. **Stop the pass here**: leave the changes uncommitted in the working tree, report what is
   pending on this branch, and end the pass.

Only after option 1 is chosen:

```bash
gt modify -a                             # amend the tip, PRESERVING its existing message
```

`gt modify` amends the branch's tip with the staged changes and auto-restacks every
descendant branch, which is the correct persistence mechanism for a stack pass: not a plain
`git commit` (which wouldn't restack) and not leaving changes uncommitted (which would carry
into the next `gt checkout` and corrupt it). Correct mechanism or not, it never runs without
that per-branch approval, and approval on one branch does not carry over to the next. That
approval covers the automatic restack too, when it lands with no conflict: rewriting a
descendant's tip SHA is a mechanical side effect of the one approved amend, not a second
action, so there is nothing separate to ask about: the descendant's own file content
never changes. A conflicted restack is the one case that stops being mechanical, and it is
gated on its own, separately, below.

**Use `gt modify -a`, not `gt modify -a -m "..."`.** The tip commit is the *author's*, not
yours; `-m` silently rewrites its message, so a branch whose tip is `cli test improvements`
comes back describing only your one-line review fix while still containing all the original
work. Amend without `-m` and the existing message is preserved. If a message was already
clobbered, recover the original from `git reflog` (`git show <pre-amend-sha>`) and restore
it with `gt modify -m "<original message>"` — the content is not lost, only the subject.

### Publishing the stack

`gt modify` is **local only**. Until the branches are pushed, the PR heads on GitHub still
point at the pre-fix commits, so nothing you did this pass is visible to anyone: review bots
cannot rescan, threads stay open, and a bot asked to reconsider a finding will re-verify the
*old* head and correctly refuse to withdraw it. Do not read those still-open threads as a
failed fix — read them as an unpublished one.

**Never run `gt submit` yourself — not with approval, not "just this once".** Publishing is
the user's action, always. A stack pass ends with the work committed locally; telling the
user it is ready to publish is where your part stops. This is stricter than the usual
ask-before-an-outward-action rule: there is no prompt that turns `gt submit` into yours to
run. Tell the user the stack is ready and let them decide when it goes out:

```bash
# The user runs this. You do not.
gt submit --stack
```

So a pass normally ends unpushed, and that is the expected outcome, not a failure. Say
plainly in the final summary that the work is committed locally, and that every thread
touched this pass stays open until the user publishes — a still-open thread after a fix
means unpublished, not unfixed.

Once the user says they have published, verify before drawing any conclusion from the
threads:

```bash
gh pr view <number> --json headRefOid --jq .headRefOid   # must equal `git rev-parse <branch>`
```

If a remote head does not match its local tip, publication was incomplete — commonly because
`gt submit` reported branches it could not restack. Do not verify only the branches that went
out. Run `gt restack` (local, but it rewrites branch tips, so ask first exactly as for
`gt modify`), routing any conflict through the gated recovery flow below, then tell the user
to re-run `gt submit --stack` and redo the
verification for every branch, since the restack changed their SHAs.

Only once every remote head matches is it meaningful to re-fetch threads.

After publishing (or immediately for a REPLY-only comment), re-fetch this branch's unresolved
threads. A bot-authored thread (CodeRabbit, Greptile) auto-resolves once it re-scans the
pushed diff, so a leftover bot thread right after a fix is expected, not a failure signal.
A **human-reviewer** thread does not auto-resolve — it stays open until the reviewer closes
it. Treat a fix addressing a human reviewer's comment as complete once you've replied
explaining what changed (this is the explicit exception in Hard Rule 1, and the reply must
describe the change, never just "Fixed"), and report it as pending human review in the final
summary, not as an error to retry. Then move to the next branch.

## Hard rules

1. **Never post a "Fixed" reply after a genuine code FIX.** Only reply for
   stale/duplicate/resolved-elsewhere/incorrect-claim cases (see Step 1), or for the one
   exception below. A code fix speaks for itself once pushed.

   *Exception — human-reviewer threads.* A bot rescans the pushed diff and closes its own
   thread, so silence works. A human's thread never auto-resolves, and the reviewer has no
   way to know what you changed. So when a FIX answers a **human** reviewer, post one
   explanatory reply saying what changed and why. It still must never be the bare word
   "Fixed": describe the change. This exception covers human threads only — for a bot
   thread after a genuine FIX, stay silent.
2. **Never manually resolve GitHub review threads** (no `resolveReviewThread` GraphQL
   mutation). CodeRabbit and Greptile auto-resolve their own threads once the branch is
   pushed; manually resolving is redundant and was explicitly called out as unwanted.
3. **Never `git stash`** in a repo where `go.mod`/toolchain files churn across branches —
   stash pops conflict. Use `gt modify` to persist per-branch instead of stashing to move
   between branches.
4. **No worktrees for this pass.** One feature/pass at a time in the main checkout.
5. **`gt modify`, not ad hoc `git commit`, between branches, and only with approval.**
   `gt modify` is the stack-native persistence step (a plain `git commit` wouldn't restack,
   and leaving branches dirty corrupts the next checkout), but it is still a commit on the
   user's branch, and the general rule "don't commit without asking" applies to it in full.
   Ask once per branch before every `gt modify` (see *Committing the branch*); if the user
   would rather amend themselves, wait for them. Always `gt modify -a` without `-m`, so the
   tip's existing message survives. Resolving a restack conflict is gated separately (see
   *If `gt modify` hits a restack conflict*), and publishing is never yours at all (Hard
   Rule 8).
6. **No FIX lands without a test that was red first**, and no branch is committed without
   running the tests that cover what changed (see *Every FIX is TDD*). "It compiles" and
   "`go vet` is clean" are not test runs. The only exception is code that genuinely cannot
   be exercised locally, which must be named as such in the final summary.
7. **Don't fix unrelated pre-existing failures** discovered along the way (e.g. a schema-sync
   test failing for reasons unconnected to any review comment). Flag them in the final
   summary; fixing them is a separate, explicitly-requested task.
8. **Never run `gt submit`.** Publishing the stack is the user's action, with no exception
   and no approval that transfers it to you. Commit locally, then tell the user the stack is
   ready. A pass that ends unpushed is a completed pass (see *Publishing the stack*).

## If `gt modify` hits a restack conflict

When amending a branch's fixes causes a conflict while restacking a descendant branch,
stop the per-branch loop where you are — don't check out elsewhere or start a fresh
`gt restack`. This is the same recovery procedure documented in the `stack-absorb`
skill's Step 4; reuse it directly:

**Stop and confirm before resolving.** A restack conflict is the one point where this pass
stops being mechanical: you are about to hand-edit files on a branch whose comments you were
never asked to touch, and `gt continue` then rewrites that branch and everything above it.
Before editing anything, show the user the conflicted branch, the exact files, and how you
intend to resolve each region, and wait. This is separate from the per-comment gate — that
one approved a fix, and the per-branch `gt modify` approval covered amending this branch's
tip, not hand-resolving files on a descendant.

1. Stay on the conflicted branch with the operation paused — the conflict markers are
   already in the working tree. `gt abort` only cancels the operation entirely.
2. `grep -n "^<<<<<<<\|^=======\|^>>>>>>>" "<file>"` to locate every conflict region.
3. Resolve each region by hand against the current descendant's content — the common
   case is "keep both sides" (two independent changes near the same spot).
4. Build/test the affected code, then confirm no markers remain:
   `grep -cE "^(<<<<<<<|=======|>>>>>>>)" "<file>"` should be 0.
5. `gt add "<file>"` for every resolved file, then `gt continue`.
6. Repeat if `gt continue` hits another conflict further up the stack.
7. Once the restack completes, re-check `git status --short` (clean) and `gt log short`
   (no "(needs restack)") before the next `gt checkout`.

## Judgment calls worth calling out explicitly

- **Merge conflicts during `gt modify`'s restack**: when a later branch's independent
  changes conflict with an earlier branch's fix, don't default to either side blindly.
  Read both, determine whether the later branch's design supersedes the earlier fix's
  *mechanism* while the *intent* still needs to be preserved (re-implement it against the
  newer structure), or whether the earlier fix is simply still correct and the later
  branch's change should adapt instead. Explain the reasoning if the user asks.
- **CodeRabbit/Greptile findings are hypotheses, not verdicts.** Before fixing, especially
  for "this violates the documented contract" or "this restriction exists in code" style
  claims, verify against the actual schema/config/code (a grep or a short subagent
  investigation is cheap compared to shipping a fix — or worse, documentation — for a
  restriction that doesn't exist).
- **A comment resolved by a later PR in the stack** still needs a reply on the *earlier*
  PR citing the later PR number and what changed there — the thread on the earlier PR
  won't auto-resolve just because a later branch fixed the same thing. Since the pass is
  bottom-up, you won't always know this yet while sitting on the earlier branch: if an
  earlier branch's comment looks like something a *later* branch in this same stack is
  likely to address (a design that visibly needs to change further upstack, a TODO
  pointing at later work), don't guess — track it (comment ID, PR number, why you suspect
  it) instead of resolving it on the spot. After the full bottom-up pass completes, revisit
  each tracked comment.

  A deferred comment re-enters the **same per-comment gate** as any other — being deferred
  buys it no shortcut. Present the finding and your proposed action, and wait for an explicit
  FIX/REPLY/SKIP. That applies even when a later branch clearly did fix it: the reply citing
  that later PR number is still a reply, so it is posted only after approval. If the decision
  is FIX, it runs red-green TDD and persists through the same per-branch `gt modify -a`
  approval as everything else, and any restack conflict goes through the gated recovery
  flow. If the pass is published
  afterwards, re-verify the affected remote heads.

## Step 2: Final summary

After the last branch (including the deferred revisit pass above), report: what was fixed
per PR, what was replied-to and why, any human-reviewer threads left pending their review,
any out-of-scope issues flagged along the way (per Hard Rule 7) for the user to pick up
separately, and anything that could not be verified locally (per Hard Rule 6).

State the publish state explicitly, since it determines what the user sees on GitHub: either
the stack was published and the remote heads were confirmed to match, or the pass is
committed locally and unpushed — in which case say so plainly and note that every thread
touched this pass stays open until it is published.