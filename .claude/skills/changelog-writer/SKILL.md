---
name: changelog-writer
description: Write changelogs for Bifrost releases. Reads git history, bumps module versions following the core→framework→plugins→transport hierarchy, writes transports/changelog.md (enterprise-style) and per-module changelog.md files, and updates version files. Invoked with /changelog-writer or /changelog-writer <transport-version>.
allowed-tools: Read, Grep, Glob, Bash, Edit, Write, Task, AskUserQuestion
---

# Changelog Writer

Generate changelogs for a new Bifrost release. Reads git history to identify changes per module, asks the user for version bump type, bumps all module versions respecting the dependency hierarchy, writes `transports/changelog.md` and per-module `changelog.md` files, and updates version files.

**IMPORTANT: This skill NEVER creates or modifies files under `docs/`.** No MDX files, no docs.json updates. Only `changelog.md` and `version` files within module directories.

## Module Hierarchy

Changes cascade down this dependency chain:

```
core → framework → plugins → transports
```

- **core** depends on nothing internal
- **framework** depends on core
- **plugins/*** each depend on core + framework
- **transports** depends on core + framework + all plugins

If core changes, every module below it must bump its version (at minimum a patch bump).

If framework changes (but not core), plugins and transports must bump.

If only a plugin changes, transports must bump.

If only transports changes, only transports bumps.

## Usage

```
/changelog-writer                    # Interactive - prompts for everything
/changelog-writer <transport-ver>    # Pre-set transport version (e.g., v1.5.0)
```

## Workflow

### Step 1: Gather Current State

Read the current version of every module:

```bash
echo "core: $(cat core/version)"
echo "framework: $(cat framework/version)"
echo "transports: $(cat transports/version)"
for d in plugins/*/; do echo "$(basename $d): $(cat ${d}version)"; done
```

To understand the previous release state, use the latest released tags (do NOT use docs/changelogs file mtimes - that directory also holds helm-, cli-, edge-, ent-, and prerelease files):

```bash
for prefix in core framework transports; do
  git tag -l "$prefix/v*" --sort=-v:refname | head -1
done
```

If a docs changelog for that transport version exists (`docs/changelogs/v<version>.mdx`), read it to know the previous versions of all modules.

### Step 2: Identify Changes Since Last Release

**The base for change detection is always determined per module from git - never from docs/changelogs filenames or file mtimes.** (docs/changelogs contains helm-, cli-, edge-, ent-, and prerelease mdx files, so "newest mdx" does not identify the last release.)

For each module, resolve the base commit in this priority order:

```bash
# 1. Latest released tag for the module, by version sort (NOT mtime, NOT alphabetical):
TAG=$(git tag -l "core/v*" --sort=-v:refname | head -1)   # framework/v*, transports/v*, plugins tags likewise

# 2. Module tags may be cut on release branches. If the tag is not an ancestor
#    of HEAD, fall back to the last commit that modified the module's version
#    file on the current branch:
if git merge-base --is-ancestor "$TAG" HEAD; then
  BASE=$TAG
else
  BASE=$(git log -1 --format=%H -- core/version)
fi
echo "core base: $BASE"
```

Then apply the hard rule: **if `git diff ${BASE}..HEAD -- <module>/` is non-empty (ignoring only the module's own `changelog.md` and `version` files), that module MUST get a version bump.** No exceptions, no heuristics.

```bash
# Changes in core
git diff --name-only ${BASE}..HEAD -- core/ ':(exclude)core/changelog.md' ':(exclude)core/version'

# Changes in framework
git diff --name-only ${BASE}..HEAD -- framework/ ':(exclude)framework/changelog.md' ':(exclude)framework/version'

# Changes in each plugin
for d in plugins/*/; do
  CHANGES=$(git diff --name-only ${BASE}..HEAD -- "$d" ":(exclude)${d}changelog.md" ":(exclude)${d}version" | wc -l)
  if [ "$CHANGES" -gt 0 ]; then
    echo "$(basename $d): $CHANGES files changed"
  fi
done

# Changes in transports
git diff --name-only ${BASE}..HEAD -- transports/ ':(exclude)transports/changelog.md' ':(exclude)transports/version'
```

List the commits in the window for changelog writing:

```bash
git log ${BASE}..HEAD --oneline --no-merges -- <module>/
```

#### Detect Database Migrations and Reversibility

Migrations live in several registries. Check every one of them, not only the config store: the log tables are migrated in `framework/logstore`, and those are the tables most likely to need a low-traffic window.

```bash
git diff ${BASE}..HEAD --name-only -- \
  framework/configstore/migrations.go \
  framework/logstore/migrations.go framework/logstore/matviews.go \
  framework/queue/sqlmigrations.go
```

For each file that changed, find the new migration entries. The config store registers them as `{IDs: []string{"..."}, run: migrationXxx}`; the others use `migrator.Migration{ID: ...}` or a named constant, so read the added migration funcs when the grep finds nothing:

```bash
git diff ${BASE}..HEAD -- framework/configstore/migrations.go | grep '^+.*IDs:'
git diff ${BASE}..HEAD -- framework/logstore/ framework/queue/ | grep -E '^\+func migration|^\+.*ID: +"'
```

For each new migration, record **every table it touches**. Resolve each `&tables.TableXxx{}` (or logstore struct) through its `TableName()`:

```bash
grep -rn "func (.*TableXxx) TableName" -A1 framework/configstore/tables framework/logstore
```

Then check each table against the **Lock Tables** list below.

For each new migration, read its `migrationXxx` function and inspect the `Rollback:` closure inside its `migrator.Migration` - this codebase requires every migration to define one, and it is the authoritative signal for reversibility:

- If `Rollback:` actually undoes the change (drops the added column/table/index it just created), the migration is **reversible**.
- If `Rollback:` returns an error explaining why it can't safely revert (e.g. "dropping this column would permanently destroy saved state"), the migration is **non-reversible** - note the stated reason, it belongs in the changelog verbatim or paraphrased.

```bash
grep -n "^func migrationXxx" -A 30 framework/configstore/migrations.go | sed -n '/Rollback: func/,/^\t\t}/p'
```

Also check whether the migration only adds nullable columns/new tables (safe for a rolling deploy - older binaries ignore the new columns) versus drops/renames/backfills existing data (unsafe to run concurrently with an older binary during a rolling upgrade).

Summarize findings for the user before writing the changelog - one line per new migration: name, the tables it touches, reversible or not with the one-line reason, and whether it touches a lock table.

#### Lock Tables

A lock table is one large enough that an `ALTER TABLE`, index build or backfill on it holds locks long enough to stall live traffic. **Any release with a migration that touches a lock table tells operators to deploy during a low-traffic window**, inside a `<Warning>` in the Database Migrations section. This applies whatever the migration does: adding a nullable column still needs a short `ACCESS EXCLUSIVE` lock, which waits behind in-flight writes and queues every later query behind it.

This list mirrors the large families (100k rows and up) in the enterprise `pg-scale-audit` scale sheet (`bifrost-enterprise/.claude/skills/pg-scale-audit/SKILL.md`, Step 0). When a family there changes, change it here too.

| Family | Tables |
|---|---|
| Request logs | `logs`, `mcp_tool_logs`, `agent_logs`, `relay_logs` |
| Append-only history (enterprise) | `enterprise_audit_logs`, `enterprise_alert_history`, `webhook_deliveries`, `async_jobs`, `warp_messages` |
| Users | `governance_users`, `enterprise_virtual_key_users`, `enterprise_mcp_tool_group_users` |
| Virtual keys | `governance_virtual_keys` |
| Per-key children | `governance_budgets`, `governance_rate_limits`, `governance_virtual_key_provider_configs`, `governance_virtual_key_provider_config_keys`, `governance_virtual_key_mcp_configs`, `governance_model_configs`, `governance_virtual_key_agent_grants`, `enterprise_user_access_profiles`, `enterprise_entity_access_profiles` |

A table the code adds later that belongs to one of these families (a new log table, a new per-key child) is a lock table too, even before this list names it. Add it here in the same change. Org entities (teams, customers, projects) and config tables (providers, keys, pricing, plugins, MCP clients, OAuth flows and tokens, client config) stay under 10k rows and are not lock tables.

Severity of the notice:

- **Low-traffic window**: any migration on a lock table.
- **Also call out boot time**: an index build, a backfill or a matview rebuild on a lock table inline in the migration (not in the background `ensure...` path). Its runtime grows with row count and blocks startup. Say how long it can take and that pods wait on the migration advisory lock meanwhile. Run `/release-checklist` for the full audit.

#### Detect Breaking Changes

A breaking change is anything that can make a working integration fail, or return different data, after the upgrade with no change on the caller's side. Find them from four sources and verify each one in the code:

1. **Declared in PR bodies.** The PR template has a "Breaking changes" section. Read every filled one in the window:

   ```bash
   for c in $(git rev-list --no-merges ${BASE}..HEAD); do
     b=$(git log -1 --format=%B $c | awk 'BEGIN{IGNORECASE=1} /^#+ *Breaking/{f=1;next} /^#+ /{f=0} f' \
       | grep -vE '^\s*$|^\s*- \[ \]|If yes, describe impact')
     [ -n "$b" ] && { echo "=== $(git log -1 --format='%h %s' $c)"; echo "$b"; }
   done
   ```

   "None", "additive" or "defaults to off" answers are not breaking. Anything naming a changed signature, a removed field or a changed response is.

2. **Go SDK surface** (core, framework and plugin modules are imported as libraries). Look for exported functions and types that were removed or renamed, exported function signatures that changed, and methods added to or changed on an exported interface (that breaks every out-of-tree implementation and mock):

   ```bash
   git diff ${BASE}..HEAD -- core framework plugins ':(exclude)*_test.go' \
     | grep -E '^-func (\([^)]*\) )?[A-Z]|^-type [A-Z]|^[+-]\s+[A-Z][A-Za-z]+\(.*\) '
   ```

   Most `-` hits are re-aligned struct fields. Grep for each removed name at HEAD before you count it.

3. **Wire-visible behaviour.** Read the release's fixes and features for any of these:
   - a request that used to succeed now gets a 4xx (new validation)
   - a response that used to be a success is now an error, or the other way round
   - a field removed, renamed or moved, or a value that changes meaning
   - an ID format or the item layout of a response changing
   - a changed default
   - bucketing, ordering or pagination that changes what an existing query returns

   A fix for a bug that was itself breaking clients is not a breaking change. A changed output that a client could reasonably depend on is, even when the new output is more correct.

4. **Mixed-version clusters.** Anything an older node cannot read during a rolling upgrade, such as a new enum value written to a shared row or a new cluster message, is breaking until every node is upgraded. Say so and tell operators to finish the upgrade before using the feature.

Deprecations are not breaking: they keep working and get a `<Note>` with the replacement and when the old form goes away.

Present the list to the user with the migration summary, one line each: what breaks, who is affected, and what to do.

### Step 3: Classify Changes and Determine Bump Types

Present the identified changes to the user and ask what type of version bump each changed module needs.

**Always ask the user with AskUserQuestion what bump type to use for each module.**

Ask for **every** module that will be bumped - both modules with code changes and modules with only cascade bumps. Use AskUserQuestion with up to 4 questions at a time (the tool's limit), batching in hierarchy order:

1. First batch: core, framework, and up to 2 plugins
2. Continue with remaining plugins and transports

For each module ask: "What type of version bump for **{module}**?"

Options:
- **patch** - Bug fixes, small improvements (0.0.X)
- **minor** - New features, non-breaking changes (0.X.0)
- **major** - Breaking changes (X.0.0)

**Note:** Minor bumps reset the patch version to 0 (e.g., `1.4.24` → `1.5.0`). Patch bumps only increment the last number (e.g., `1.4.24` → `1.4.25`).

### Step 4: Calculate New Versions

Apply version bumps. Semver rules:

- **patch**: `1.4.4` → `1.4.5`
- **minor**: `1.4.4` → `1.5.0`
- **major**: `1.4.4` → `2.0.0`

Calculate new versions for ALL modules following the cascade rules:

```
new_core_version = bump(current_core, user_chosen_bump) if core changed, else current_core
new_framework_version = bump(current_framework, user_chosen_bump) if framework changed, else patch_bump(current_framework) if core changed, else current_framework
new_plugin_X_version = bump(current_plugin_X, user_chosen_bump) if plugin_X changed, else patch_bump(current_plugin_X) if core or framework changed, else current_plugin_X
new_transport_version = bump(current_transport, user_chosen_bump) if transport changed, else patch_bump(current_transport) if any upstream changed
```

**Present the version plan to the user for confirmation before proceeding.**

Show a table like:

```
Module             Current    New       Bump Type    Reason
core               1.4.4      1.5.0    minor        code changes
framework          1.2.23     1.3.0    minor        cascade from core
governance         1.4.24     1.4.25   patch        cascade from core+framework
...
transports         1.4.9      1.5.0    minor        cascade from all
```

Wait for user confirmation. If they want to adjust any version, update accordingly.

### Step 5: Collect and Write Changelog Entries

For each module, compose changelog entries from the git log.

**Read the actual git commits and changed code** to write meaningful entries:

```bash
# For each changed module, get detailed commit messages
git log ${BASE}..HEAD --oneline --no-merges -- core/
git log ${BASE}..HEAD --oneline --no-merges -- framework/
# etc.
```

#### One Entry Per Feature (Collapse Follow-Ups)

A release window usually contains several commits for the same piece of work: one that introduces a feature and a tail of follow-up fixes, polish and additions to it. Group the commits by feature **before** writing anything, then write **one entry per feature that describes what ships**, not the history of how it got there.

- A follow-up fix to a feature introduced in the same release window is **not a bug fix** for the reader: no released version ever had the broken behaviour. Fold it into the feature's entry, or drop it if it adds nothing the reader can observe. Never write "feat: X" and then "fix: Y in X" for the same window.
- Follow-up additions to an in-window feature (extra fields, another provider, a UI surface, an example plugin, a migration) fold into the same entry as part of the feature's scope.
- Never cite PR numbers in an entry. The only per-entry attribution is the `(thanks [@username](...)!)` credit for outside contributors (see "Credit Outside Contributors" below).
- An entry goes under `fix:` / `## 🐞 Fixed` **only when the bug existed in a previously released version**. A `fix:` commit prefix does not decide this; classify by what a user of the previous release would have seen. When in doubt, check whether the code being fixed exists at the previous release tag:

```bash
# 0 files means the symbol was introduced in this window: the fix is a follow-up, fold it into the feature entry
git grep -l 'ConnectionCheckerManager' <previous-tag> -- core/ framework/ plugins/ transports/ ui/ | wc -l
```

- The same rule applies to roll-up changelogs (for example a GA release consolidating several prereleases): the "previous release" is the one the roll-up is written against, so fixes to anything introduced in the consolidated prereleases fold into the corresponding feature entry.
- Independent fixes to pre-existing behaviour that happen to share one PR stay separate entries only if they describe different user-visible problems; one user-visible problem with several root causes is one entry.

Worked example: a window containing `feat: add batch accounting engine`, `feat: report batch usage to governance`, `fix: handle log cost recalculation for batch`, `fix: stop background recalculation zeroing batch rows` and `fix: adds batch types in filters` produces a single `Batch Accounting` entry describing settlement, governance reporting, recalculation and the log filters, and nothing under Fixed.

#### Credit Outside Contributors

For each commit that references a PR number (e.g., `#1234`), check if the author is an outside contributor. The PR number is only used for this lookup and never appears in the changelog:

```bash
# Get the repo name
REPO=$(gh repo view --json nameWithOwner --jq '.nameWithOwner')

# For each PR number found in commits:
gh api "repos/$REPO/pulls/<PR_NUMBER>" --jq '"\(.number) \(.user.login) \(.author_association)"'
```

**`author_association` values:**
- `MEMBER`, `OWNER`, `COLLABORATOR` → internal team, no credit needed
- `CONTRIBUTOR`, `FIRST_TIMER`, `FIRST_TIME_CONTRIBUTOR`, `NONE` → outside contributor, credit them

**How to credit:**

Use a markdown link to the contributor's GitHub profile: `[@username](https://github.com/username)`

- In **transports/changelog.md** (enterprise-style): append `(thanks [@username](https://github.com/username)!)` to the description
  - Example: `- **Logprobs JSON Tag** - Fixed logprobs JSON tag in BifrostResponseChoice (thanks [@contributor](https://github.com/contributor)!)`
- In **per-module changelog.md** (flat-list): append `(thanks [@username](https://github.com/username)!)` to the entry
  - Example: `- fix: fixed logprobs JSON tag in BifrostResponseChoice (thanks [@contributor](https://github.com/contributor)!)`

If multiple PRs from the same outside contributor are grouped into one entry, credit them once.

#### Collect Closed GitHub Issues

Gather **every** GitHub issue closed in this release so they can be listed in the `## 🐙 Closed GitHub Issues` section of `transports/changelog.md`. Each issue MUST be rendered as a markdown link.

For each PR in the release window, query its linked closing issues (this catches `Closes #N` / `Fixes #N` links even when the commit subject doesn't mention them):

```bash
# For each PR number in the release window:
gh api graphql -f query="query{repository(owner:\"maximhq\",name:\"bifrost\"){pullRequest(number:PR_NUMBER){closingIssuesReferences(first:100){nodes{number title}}}}}" \
  --jq '.data.repository.pullRequest.closingIssuesReferences.nodes[]? | "#\(.number)\t\(.title)"'
```

Also grep commit bodies for closing keywords as a fallback (some issues are linked only in the message text):

```bash
git log ${BASE}..HEAD --no-merges --pretty=format:"%B" | grep -ioE "(close[sd]?|fix(e[sd])?|resolve[sd]?) +#[0-9]+" | sort -u
```

Merge both sources and **deduplicate by issue number** before confirming/rendering (e.g. collect all `#N` values and `sort -un`), so an issue linked via both `closingIssuesReferences` and a commit-body keyword appears only once.

Confirm each issue's state and final title before listing it:

```bash
gh api repos/maximhq/bifrost/issues/<ISSUE_NUMBER> --jq '"#\(.number) [\(.state)] \(.title)"'
```

Render every closed issue as a markdown link in ascending issue-number order:

```markdown
- [#3795](https://github.com/maximhq/bifrost/issues/3795) - MCP tools fail with Bedrock provider in v1.5.0
```

If an issue's title is generic or unhelpful (e.g. just `[Bug Report]`), read the issue body and write a short, specific description instead.

**Present the draft entries to the user for review before writing files.**

#### Per-Module changelog.md (core, framework, plugins)

Write simple flat-list entries to each module's `changelog.md`:

```markdown
- fix: description of what was fixed
- feat: description of new feature
- hotfix: description of urgent fix
```

For modules with only cascading bumps (no code changes), add a `chore:` entry describing which upstream dependencies were bumped. **No changelog should ever be left empty.** Example:

```markdown
- chore: upgraded core to v1.5.0 and framework to v1.3.0
```

If only one upstream changed, mention just that one (e.g., `- chore: upgraded core to v1.5.0`). Always use the actual new versions of the upstream modules.

**Formatting rules for per-module changelogs:**
- Each entry starts with `- ` followed by the type prefix and colon
- Use `fix:`, `feat:`, `hotfix:`, or `chore:` prefixes
- Every breaking change (see "Detect Breaking Changes") gets a `<Warning>` block indented under the entry that introduced it, in the module where it lives: Go API breaks in the module that exports the symbol, behaviour breaks in the module that changed it. Deprecations get a `<Note>`
- Keep entries concise - 1 line per change unless a breaking change note is needed
- No PR numbers: never append `(#1234)`. Only outside contributors get a `(thanks [@username](https://github.com/username)!)` credit
- One entry per feature: follow-up fixes and additions to a feature introduced in the same window fold into that feature's `feat:` entry, and `fix:` is reserved for bugs that existed in the previous release (see "One Entry Per Feature" above)

#### transports/changelog.md (Enterprise-Style Format)

The transports changelog uses a categorized format with bold names. Write it using this template:

```markdown
## ✨ Features

- **Feature Name** - Description of the feature
- **Feature Name** - Description of the feature

## ⚠️ Breaking Changes

- **Breaking Change Name** - One line on what changed.
  <Warning>
  Who is affected, what they see now versus before, and exactly what to do (the new call, field or setting to use).
  </Warning>

## 🐞 Fixed

- **Bug Name** - Description of what was fixed
- **Bug Name** - Description of what was fixed

## 🗄️ Database Migrations

- **migration_id** - What it changes. Reversible: rolls back cleanly by dropping the added column/table. / Non-reversible: <reason from the Rollback closure>.
- **Lock tables** - None of these migrations touches a lock table. They change <tables>, so no low-traffic window is needed.

<!-- or, when any migration touches a lock table: -->
<Warning>
This release changes lock tables: `migration_id` alters `logs` and `mcp_tool_logs`. On large tables the change takes locks that block writes while it waits and runs. Deploy during a low-traffic window.
</Warning>

## 🐙 Closed GitHub Issues

- [#1234](https://github.com/maximhq/bifrost/issues/1234) - Issue title
- [#1235](https://github.com/maximhq/bifrost/issues/1235) - Issue title
```

**Formatting rules for transports/changelog.md:**
- Section order: `## ✨ Features`, `## ⚠️ Breaking Changes`, `## 🐞 Fixed`, then the remaining sections
- Each entry uses **bold name** followed by a spaced hyphen ( - ) and description
- **Never use em dashes (—) or en dashes (–)** anywhere in changelog output - not in transports/changelog.md, per-module changelog.md files, or docs MDX. Use a spaced hyphen ( - ), a colon, or a sentence break instead. This applies to every section, including issue titles copied from GitHub: rewrite em and en dashes in a copied title to a spaced hyphen. Leave ordinary hyphens alone - they are part of the words themselves (`tool-use`, `non-WAV`, `openai-go`), and rewriting them corrupts the title.
- Keep descriptions concise - 1-2 lines max per bullet
- **No PR numbers** anywhere in changelog output - not as `(#1234)` suffixes, not as `PR #1234`, not in prose ("added in #1234"). This applies to transports/changelog.md, per-module changelog.md files and docs MDX. Outside contributors still get `(thanks [@username](https://github.com/username)!)`; internal authors get nothing. Issue links in `## 🐙 Closed GitHub Issues` are issues, not PRs, and stay
- Group related commits into a single bullet point: one bullet per feature, with its in-window follow-up fixes and additions folded in (see "One Entry Per Feature" above); `## 🐞 Fixed` is reserved for bugs that existed in the previous release
- Include changes from ALL modules (transports is the top-level summary)
- Always include a `## ⚠️ Breaking Changes` section, placed after `## ✨ Features` and before `## 🐞 Fixed` (directly before Fixed when there are no features), and never omit it. List every breaking change found in "Detect Breaking Changes" (Go SDK and HTTP alike) as its own bullet, each with a `<Warning>` block that says who is affected, what changes, and what to do. A breaking change is never only a footnote under a feature or fix: if the feature or fix also has a bullet, that bullet says "See Breaking Changes" and the `<Warning>` lives in this section. If nothing breaks, write the single line `- No breaking changes in this release.`
- Deprecations are not breaking: a `<Note>` under the feature or fix bullet, naming the replacement and when the old form is removed
- Omit sections that have no entries (e.g., if there are no features, skip the Features section); Breaking Changes and Database Migrations are the exceptions and always appear
- If the release has only cascading bumps and no meaningful features or fixes, add a `## 🔧 Maintenance` section with an entry like: `- **Dependency Upgrades** - Bumped core to v1.5.0 and framework to v1.3.0 across all modules`
- Always include a `## 🗄️ Database Migrations` section (see "Detect Database Migrations and Reversibility" above) - unlike the other sections, this one is never omitted. If `framework/configstore/migrations.go` changed in the release window, add one bullet per new migration, named by its migration ID, stating what it changes, and explicitly saying **Reversible** or **Non-reversible** with the one-line reason pulled from the `Rollback:` closure. Non-reversible migrations should stand out - consider a `<Warning>` block for any that drop or transform existing data, since those are unsafe to roll back mid-deploy. If no migration registry changed in the release window, still add the section with a single line: `- No new database migrations in this release.`
- When there are migrations, always state the lock-table verdict (see "Lock Tables"). If any migration touches a lock table, add a `<Warning>` that names each such migration and its tables and tells operators to deploy during a low-traffic window, plus the boot-time note when the work runs inline. If none does, end the list with a `**Lock tables**` bullet naming the tables touched and saying no low-traffic window is needed. Copy the same `<Warning>` under the migration's entry in `framework/changelog.md`
- Add a `## 🐙 Closed GitHub Issues` section listing **every** issue closed in this release (see "Collect Closed GitHub Issues" above). Each entry MUST be a markdown link to the issue: `- [#NUMBER](https://github.com/maximhq/bifrost/issues/NUMBER) - Issue title`. Omit the section only if no issues were closed.

### Step 6: Update Version Files

Update the `version` file in each module that was bumped:

```bash
echo "{new_version}" > core/version
echo "{new_version}" > framework/version
echo "{new_version}" > transports/version
echo "{new_version}" > plugins/{plugin}/version
```

**Do NOT update go.mod files** - that is handled separately by the developer as part of the release process.

### Step 7: Present Summary

After all files are written, present a summary:

```
## Changelog Written: v{new_transport_version}

### Files Modified:
- transports/changelog.md
- core/changelog.md
- framework/changelog.md
- plugins/{changed_plugins}/changelog.md
- {list of version files updated}

### Version Bumps:
{table of old → new versions}

### Breaking Changes:
{one line per breaking change, or "None"}

### Lock Tables:
{migrations that touch a lock table and their tables, with "deploy during a low-traffic window", or "No migration touches a lock table"}

### Next Steps:
1. Review the changelogs
2. Update go.mod files with new dependency versions
3. Run `go mod tidy` in each module
4. Create the docs/changelogs MDX file and update docs.json manually
5. Tag the release: git tag v{new_transport_version}
```

## Error Handling

### No Changes Detected
If git diff shows no changes since the last release:
```
No changes detected since the last release (v{last_version}).
Are you sure you want to create a new changelog?
```
Ask the user to confirm or provide a different base commit/tag.

### Version Conflict
If the calculated new version already has a changelog file in docs:
```
A changelog for v{version} already exists at docs/changelogs/v{version}.mdx.
Would you like to:
1. Continue anyway (version files and changelog.md will be overwritten)
2. Choose a different version number
```

### Missing Module Version File
If a version file is missing:
```bash
# Fallback: read version from go.mod
grep "^module" {module}/go.mod
```
Ask the user what version to use.

## Project Directory Reference

```
bifrost/
├── core/
│   ├── version              # Plain text: "1.5.0"
│   ├── changelog.md         # Simple flat-list format
│   └── go.mod
├── framework/
│   ├── version              # Plain text: "1.3.0"
│   ├── changelog.md         # Simple flat-list format
│   └── go.mod
├── plugins/
│   ├── governance/
│   │   ├── version
│   │   └── changelog.md     # Simple flat-list format
│   ├── jsonparser/version
│   ├── litellmcompat/version
│   ├── logging/
│   │   ├── version
│   │   └── changelog.md     # Simple flat-list format
│   ├── maxim/version
│   ├── mocker/version
│   ├── otel/version
│   ├── semanticcache/version
│   └── telemetry/version
├── transports/
│   ├── version              # Plain text: "1.5.0"
│   ├── changelog.md         # Enterprise-style format (✨ Features / 🐞 Fixed / 🐙 Closed GitHub Issues)
│   └── go.mod
└── docs/
    ├── changelogs/          # ⚠️ DO NOT TOUCH - MDX files managed separately
    └── docs.json            # ⚠️ DO NOT TOUCH - navigation managed separately
```

## Plugin List (Alphabetical Order)

This is the canonical order for plugins:

1. governance
2. jsonparser
3. litellmcompat
4. logging
5. maxim
6. mocker
7. otel
8. semanticcache
9. telemetry
