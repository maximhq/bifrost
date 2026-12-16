
---
name: resolve-pr-comments
description: Resolve all unresolved PR comments interactively. Makes local edits only—NEVER commits or pushes. Use when asked to resolve PR comments, address review feedback, handle CodeRabbit comments, or fix PR review issues. Invoked with /resolve-pr-comments <PR_NUMBER> or /resolve-pr-comments <owner/repo> <PR_NUMBER>.
allowed-tools: Read, Grep, Glob, Bash, Edit, Write, WebFetch, Task, AskUserQuestion, TodoWrite
---

# Resolve PR Comments

An interactive workflow to systematically address all unresolved PR review comments.

## Usage

```
/resolve-pr-comments <PR_NUMBER>
/resolve-pr-comments <owner/repo> <PR_NUMBER>
```

If no repo is specified, uses the current git repository's remote origin.

**Before starting the workflow** - if the flow is in Plan Model - ask if the user wants to move to default mode to solve the comments one by one. Mention that each PR resolve has planning attached to it.

## Workflow Overview

1. **Detect repository** - Get owner/repo from git remote or user input
2. **Fetch unresolved comments** - Use GitHub GraphQL API (REST doesn't expose resolved status). Paginate through `reviewThreads` (cursor-based) so all pages are checked when a PR has more than 100 threads.
3. **Create tracking file** - Maintain state across the session
4. **For each comment**:
   - Get full details and any existing replies
   - Find the theme the comment belongs to and audit every sibling case in the PR diff (see "Find the theme before proposing a fix")
   - Show the diff view of existing code in a proper diff view
   - Before suggesting the fix - do the research via documentations. And present all that docs research and relevant links to the user with the fix. Use context 7. **MAKE SURE YOU DO THIS ALWAYS**
   - Present to user with options (FIX, REPLY, SKIP)
   - Wait for user decision
   - Execute the action
   - Update tracking
5. **Verify resolution** - Check remaining unresolved count
6. **Repeat until done** - Continue until all comments resolved

## Step 1: Detect Repository

If repository not provided, detect from git remote:

```bash
git remote get-url origin | sed -E 's|.*github.com[:/]([^/]+/[^/.]+)(\.git)?|\1|'
```

## Step 2: Fetch Unresolved Comments (GraphQL)

The REST API does NOT expose resolved/unresolved status. Use GraphQL.

**Important:** `reviewThreads` returns at most 100 threads per request. PRs with many review threads (e.g. large CodeRabbit reviews) need **pagination** or you will only see the first 100 threads and miss unresolved ones on later pages. Always paginate until `pageInfo.hasNextPage` is false so the count and list are complete.

### Single-page query (first 100 threads only)

```bash
gh api graphql -f query='
{
  repository(owner: "OWNER", name: "REPO") {
    pullRequest(number: PR_NUMBER) {
      reviewThreads(first: 100) {
        pageInfo { hasNextPage endCursor }
        nodes {
          isResolved
          comments(first: 1) {
            nodes {
              databaseId
              path
              body
              author { login }
            }
          }
        }
      }
    }
  }
}'
```

Extract unresolved (single page):
```bash
... | jq -r '.data.repository.pullRequest.reviewThreads.nodes[] | select(.isResolved == false) | "\(.comments.nodes[0].databaseId)|\(.comments.nodes[0].path)|\(.comments.nodes[0].author.login)"'
```

Avoid parsing `body` in the same jq pass if you paginate—comment bodies can contain control characters and break jq. Fetch full body per comment via REST when presenting (see Step 4).

### Paginate to collect all unresolved threads

Use cursor-based pagination so every thread is considered:

1. First request: `reviewThreads(first: 100)` (no `after`).
2. From the response: read `pageInfo.hasNextPage` and `pageInfo.endCursor`.
3. Next request: `reviewThreads(first: 100, after: $endCursor)`.
4. Append unresolved from this page to your list (id, path, author only).
5. Repeat from step 2 until `hasNextPage` is false.

Example loop (collects id|path|author for all unresolved; write to a file or variable):

```bash
CURSOR=""
while true; do
  if [ -z "$CURSOR" ]; then
    RESP=$(gh api graphql -f query='
      query {
        repository(owner: "OWNER", name: "REPO") {
          pullRequest(number: PR_NUMBER) {
            reviewThreads(first: 100) {
              pageInfo { hasNextPage endCursor }
              nodes {
                isResolved
                comments(first: 1) {
                  nodes { databaseId path author { login } }
                }
              }
            }
          }
        }
      }')
  else
    RESP=$(gh api graphql -f query='
      query($after: String) {
        repository(owner: "OWNER", name: "REPO") {
          pullRequest(number: PR_NUMBER) {
            reviewThreads(first: 100, after: $after) {
              pageInfo { hasNextPage endCursor }
              nodes {
                isResolved
                comments(first: 1) {
                  nodes { databaseId path author { login } }
                }
              }
            }
          }
        }
      }' -f after="$CURSOR")
  fi
  # Append unresolved from this page (id|path|author only; no body to avoid control chars)
  echo "$RESP" | jq -r '.data.repository.pullRequest.reviewThreads.nodes[] | select(.isResolved == false) | .comments.nodes[0] | "\(.databaseId)|\(.path)|\(.author.login)"'
  HAS_NEXT=$(echo "$RESP" | jq -r '.data.repository.pullRequest.reviewThreads.pageInfo.hasNextPage')
  CURSOR=$(echo "$RESP" | jq -r '.data.repository.pullRequest.reviewThreads.pageInfo.endCursor // ""')
  [ "$HAS_NEXT" != "true" ] || [ -z "$CURSOR" ] && break
done
```

Total unresolved count = number of lines output. Use the comment `databaseId` values to fetch full body via REST when presenting each comment (Step 4).

## Step 3: Create Tracking File

Create at `/tmp/pr-review/pr-<NUMBER>-comments.md`:

```markdown
# PR #<NUMBER> Comment Review (<owner>/<repo>)

## Summary
- Total unresolved: <count>
- Fixed: 0
- Replied: 0
- Skipped: 0

## Comments to Address
| # | ID | File | Issue | Status |
|---|-----|------|-------|--------|
| 1 | 12345 | src/foo.ts | Missing validation | pending |

## Actions Taken
| ID | Action | Details |
|----|--------|---------|
```

## Step 4: Present Each Theme

Group the unresolved comments by theme first (see "Find the theme before
proposing a fix" below). Ask once per theme, not once per comment: a theme
with one comment and no siblings is still presented this way. Present each
theme in this format:

```
**Theme #<N>/<TOTAL>: <the rule the code should obey, in one sentence>**

**Comments it covers:**
- ID <ID> - <File>:<line> - <Summary of the comment's concern>
- ID <ID> - <File>:<line> - <...>

**Sibling cases the audit found:**
- <File>:<line> - affected | not affected (<the line that proves it>) | not reachable
- <"none: the class has one member" when the audit found nothing more>

**Current code state:**
<Show relevant code snippet if applicable - READ THE FILE>

**Documentations referred**
For anything related to LLM calls (in /core module) - make sure you refer to the documentation. You have access to web_search and context7. and show that too 

**Options:**
1. **FIX the class** - <Describe the fix for every affected member, and the test that pins the class>
2. **FIX the reported case only** - <Describe the point fix, and name the members it leaves>
3. **REPLY** - <Describe the reply explaining why no fix needed>
4. **SKIP** - Move on without action

**My recommendation:** <OPTION> - <Brief reasoning>

Go ahead?
```

### Find the theme before proposing a fix

A comment names one case. The defect is usually a rule that several places
break, and a point fix leaves the siblings for the next review round. Before
presenting a FIX:

1. **Name the theme in one sentence, as a rule the code should obey**, not as
   the reported symptom. Comments that reduce to the same sentence are one
   theme: present and fix them together.
2. **Check earlier rounds.** A second finding on one function, or one caused by
   an earlier fix on this PR, means that fix was a point fix. Say so.
3. **Enumerate every member of the class across the whole change.** First
   check whether the PR is part of a stack (`gt log short`, or a PR base that
   is another feature branch). If it is, a later branch can add a sibling case
   that `gh pr diff` never shows: audit the whole stack diff
   (`git diff <trunk>...<stack tip>`), or stop and use the
   `resolve-pr-comments-stack` skill, which fixes each member on the branch
   that owns it. For a standalone PR, use `gh pr diff <PR_NUMBER> --name-only`
   and read the changed code. Walk every caller, every branch of the switch,
   every type, every field, every path that reaches the same state. Mark each
   as affected, not affected (with the line that proves it), or not reachable.
4. **Present the theme**: the rule, the comments it covers, the extra members
   the audit found, and the class fix. Offer "fix only the reported case" as
   an explicit option; the user still approves before any edit.
5. **Pin the class with a test that fails by name for a new member.** Use a
   reflection or schema walk when the class is "every field". A table over the
   siblings is not enough on its own: a table of cases A and B still passes
   when case C is added later. So check the table against an authoritative
   list of the class (the enum's values, the schema's fields, the switch's
   cases, the registered types) and fail when a member has no row. When no
   such list exists, say so and name the members the table covers. A test for
   the reported case alone does not close a theme.

Members of the class are in scope; unrelated cleanups are not.

When the root cause sits in code the PR does not change, ask whether the
failure could happen before the PR:

- **Reachable before the PR**: a pre-existing defect. REPLY with the file and
  line, and the path that reached it before.
- **Newly reachable because of the PR** (the PR passes the unchanged code a new
  input, calls it from a new path, or turns on a mode it never ran in): the PR
  introduced the observable regression. That is a FIX: guard or adapt in the
  PR's own code, or fix the helper when that is the smaller and safer change.
  Present it like any other fix, with the path the PR opened.

### Getting Full Comment Details

```bash
gh api repos/OWNER/REPO/pulls/PR_NUMBER/comments --paginate | jq -r '.[] | select(.id == COMMENT_ID) | .body'
```

### Checking for Existing Replies

```bash
gh api repos/OWNER/REPO/pulls/PR_NUMBER/comments --paginate | jq '.[] | select(.id == COMMENT_ID or .in_reply_to_id == COMMENT_ID) | {id, user: .user.login, body: (.body | gsub("\n"; " ") | .[0:150])}'
```

## Step 5: Execute Actions

**CRITICAL: Do NOT reply to PR comments until changes are pushed to the remote.** The reviewer cannot verify fixes until the code is pushed. Collect all fixes locally. This skill NEVER commits or pushes—the user handles that manually.

### For FIX:
1. Make the code change using Edit tool
2. Before applying the changes take approval from the user. DO NOT DIRECTLY MAKE CHANGE BEFORE user says yes. Also give an option to suggest the changes to code.
3. Track the fix locally in the tracking file (do NOT reply yet)
4. Continue to next comment

### For REPLY (non-code responses like "out of scope", "intentional design"):
These can be posted immediately since they don't require code verification. Use the **replies** endpoint only (see below).

## Reply endpoint (use this only)

To reply to a review comment, use the dedicated replies endpoint. **Do not** use `POST .../pulls/PR_NUMBER/comments` with `in_reply_to` — that returns 422 (in_reply_to is not a permitted key for create review comment).

```bash
gh api repos/OWNER/REPO/pulls/PR_NUMBER/comments/COMMENT_ID/replies -X POST -f body="<your reply>"
```

- `COMMENT_ID` is the numeric comment id (same as GraphQL `databaseId` from the thread's first comment).
- Request body: only `body` (string). No `in_reply_to`, `commit_id`, or path params.

## Step 5a: Run the tests, then hand over the harness command

After the local edits for a comment (or for the batch), run the tests yourself and report the result. Do **not** run the provider harness - that run is the user's to trigger.

Use the Makefile recipes, never raw `go test`. A non-exempt wire-visible change on any layer of the request path (`core/`, `framework/`, `transports/bifrost-http/`, `plugins/`) requires the regression tests from AGENTS.md "Testing" rather than treating them as optional - unit tests plus a provider-harness case. When `core/` or a provider package is touched, `make test-core` is the canonical provider-test harness, and AGENTS.md names it and the unit tests together as the agent's finish line.

```bash
# scoped to the tests you touched (preferred; PATTERN is a regex)
make test-core PROVIDER=<provider> PATTERN=<regex>

# a single exact subtest
make test-core PROVIDER=<provider> TESTCASE=<leaf-subtest-name>
```

Report which scope ran, with pass and fail counts. A bare `make test-core PROVIDER=<provider>` runs only the live `Test<Provider>` e2e umbrella and skips every standalone unit test in that package, so it is never a substitute for a scoped run.

A fix to MCP behaviour (MCP clients, `/mcp`, tool execution, MCP tools in inference, filtering, Virtual MCPs, per-user discovery, MCP logs) needs MCP harness cases instead of a provider-harness case: write them from `.claude/skills/mcp-harness/SKILL.md` and run them yourself with `TESTS=<ID>,<ID> make run-mcp-harness-test`, since that harness is hermetic. Report the IDs and results; hand over the provider-harness block below only when the fix also changes how a provider converts tool definitions or tool calls.

A fix to semantic cache behaviour (what the cache writes, hits or replays, `cache_debug` and the cache headers, identity scoping, the clear endpoints, the plugin's config, the vector stores) needs semantic cache wiring rows instead of a provider-harness case: write them from `.claude/skills/semantic-cache-wiring/SKILL.md` in its generator (the collection is not committed), run the offline checks from skill section 5 (unit tests on the plugin's fake stores, the transport tests, `node tests/e2e/api/runners/lib/semantic-cache-wiring.test.mjs`) with the commands as the section writes them, since no Makefile recipe runs plugin or transport tests by name and the raw `go test` rule above is about provider tests, and close the report with skill section 5's block in place of the provider-harness block below: the whole plugin package, whose existing tests need `OPENAI_API_KEY` and a running Weaviate and skip themselves without them, and the suite's live run scoped to the folders the fix reaches. Both need provider keys and are paid. Report a skipped test as skipped, never as passed. Hand over the provider-harness block as well only when the fix also changes what a provider receives or returns on a request the cache does not answer.

A fix to routing behaviour (model routers, conditional and classifier, the model catalog and key aliases, virtual key routing and governance load balancing, key selection, key pins and direct keys, session affinity, fallbacks and retries, `routing_info` and the routing log) needs routing harness cases instead of a provider-harness case: write them from `.claude/skills/routing-harness/SKILL.md`, extending the generator when it has no step for the case, regenerate the collections, run the Go tests from skill section 5 with the commands as the section writes them (no Makefile recipe runs these packages' tests by name, and the raw `go test` rule above is about provider tests) and `node tests/e2e/api/collections/collection-scripts.test.mjs`, and close the report with the routing harness runs (skill section 5) in place of the provider-harness block below, since those runs are paid. Hand over the provider-harness block as well when the fix also changes what a provider receives or returns, or touches an existing routing folder in `provider-harness.json`.

Close the report with this block. Both commands must be final and copy-pasteable: the `make dev` line that starts the server, and the single-line `make run-provider-harness-test` line that runs against it. Do not draw a box around them, since border characters make the commands impossible to select.

**RUN THE PROVIDER HARNESS.** Unit tests are green. The live run is yours to trigger.

```bash
# 1. port 8080 must be free
lsof -nP -iTCP:8080 -sTCP:LISTEN

# 2. start Bifrost from the code under test, then wait for /health
make dev APP_DIR=$(pwd)/tests/integrations/python

# 3. run the harness against that server
make run-provider-harness-test PROVIDER=<provider> FEATURE="<keyword>"
```

Do not pass `APP_DIR` or `CI=1` to `run-provider-harness-test`. `APP_DIR` already defaults to `tests/integrations/python` (Makefile:2255), the same profile `make dev` is pointed at, and `CI=1` suppresses the interactive HTML viewer that makes a live run readable. `make dev` is the one that needs `APP_DIR` spelled out, because it is what decides which code and config the server runs.

**Never print the block with a placeholder still in it.** `<provider>` and `<keyword>` are for this template only. Substitute the real values for the change before showing it, so every line can be pasted straight into a shell, and say in one line why that scope covers the change. If the change is not wire-visible (comments, renames, test-only edits), skip the block and say it is exempt instead.

## Step 5b: Push and Reply to FIX comments

After ALL comments have been addressed locally:

1. Ask user if they have pushed these changes to remote. Yes/No
2. **Only after push succeeds**, reply to each FIX comment using the replies endpoint:
   ```bash
   gh api repos/OWNER/REPO/pulls/PR_NUMBER/comments/COMMENT_ID/replies -X POST -f body="Fixed - <description of change>. See updated code."
   ```

### Batch workflow (fix all → push → post all)

If the user says e.g. "resolve all comments then push then post", you may:
1. Apply all FIX and REPLY decisions locally (with user approval per comment or bulk approval).
2. Ask user to push.
3. After push, post all replies in sequence: FIX replies first, then any REPLY-only replies, using the same `.../comments/COMMENT_ID/replies` endpoint for each.

### Common Reply Templates

**Out of scope:**
```
This is a valid improvement but out of scope for this PR. Tracked for future work.
```

**Already addressed:**
```
Already addressed - <variable/file> now has <fix>. See line <N>.
```

**Intentional design:**
```
This is intentional. <Explanation of why the current approach is correct>.
```

**Different module:**
```
This comment refers to <module> which is a different module not modified in this PR. It's working as-is.
```

**Asking bot to verify:**
```
This is solved, can you check and resolve if done properly?
```

## Step 6: Verify Resolution

After addressing comments, check remaining unresolved count. If the PR has more than 100 review threads, use the same pagination loop as in Step 2 and count unresolved across all pages; a single-page query only sees the first 100 threads.

Single-page check (first 100 threads only):
```bash
gh api graphql -f query='...' | jq '[.data.repository.pullRequest.reviewThreads.nodes[] | select(.isResolved == false)] | length'
```

If count is 0 (across all pages), report success. If comments remain:
- Some bots (like CodeRabbit) take time to auto-resolve
- User may need to push code changes first
- Re-run the workflow to address remaining comments

## Important Notes

1. **NEVER commit or push changes** - This skill only makes local edits. The user handles `git add`, `git commit`, and `git push` themselves. Do not run any git commit or git push commands.
2. **NEVER reply "Fixed" until code is pushed** - The reviewer cannot verify fixes until they're on the remote. Make all fixes locally. Only reply to FIX comments after the user confirms they have pushed (the user pushes manually).
3. **Always read the file** before suggesting fixes - understand context
4. **Check for existing replies** in the thread before responding
5. **Wait for user approval** on each action - never auto-fix without confirmation
6. **Update tracking file** after each action
7. **Some bots are slow** - CodeRabbit may take minutes to auto-resolve after push
8. **User pushes manually** - This skill never commits or pushes; the user must push code changes before expecting auto-resolution of FIX actions
9. **Never run the provider harness** - run the tests via `make test-core`, then print the Step 5a block with both final commands filled in so the user runs the harness themselves

## Error Handling

- If `gh` not authenticated: `gh auth login`
- If repo not found: verify owner/repo spelling
- If PR not found: verify PR number exists
- If comment ID invalid: re-fetch unresolved comments (may have been resolved)
- If reply returns 422 "in_reply_to is not a permitted key": you are using the wrong endpoint. Use `POST .../pulls/PR_NUMBER/comments/COMMENT_ID/replies` with only `-f body="..."`, not the create-comment endpoint.