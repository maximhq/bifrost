#!/usr/bin/env bash
# The record a release run keeps of the image index it published, and the
# lookup the repair workflow uses to read it back. The record is a run artifact
# of the release workflow, so only a run of that workflow can have written it;
# repair signs the digest and commit of the record, never values typed into a
# form.
#
#   write <file>
#     Writes {schema, repository, version, flavor, index_digest, commit} from
#     VERSION, FLAVOR, INDEX_DIGEST, COMMIT and GITHUB_REPOSITORY.
#   find <artifact name>
#     Prints run-id=<id> (also to GITHUB_OUTPUT) of the newest run that holds
#     the artifact and is a run of RECORD_WORKFLOW
#     (.github/workflows/release-pipeline.yml) on RECORD_BRANCH (main) of
#     GITHUB_REPOSITORY itself, started by a push or a dispatch. A run names
#     its ref only by short name, which a tag can share with the branch, so the
#     run's commit must also be on the branch as the repository holds it now,
#     and nothing is accepted while a tag of that name exists or the branch
#     cannot be read. Exit 3 when no such run holds it. Uses `gh api`.
#   load <file>
#     Checks the record against VERSION, FLAVOR and GITHUB_REPOSITORY and
#     writes index-digest= and commit= to GITHUB_OUTPUT. Exit 4 on a mismatch.
set -euo pipefail

OUTPUT="${GITHUB_OUTPUT:-/dev/null}"
REPO="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
sub="${1:-}"
arg="${2:?usage: $0 write|find|load <file or artifact name>}"

case "$sub" in
  write)
    [[ "${INDEX_DIGEST:-}" =~ ^sha256:[0-9a-f]{64}$ && "${COMMIT:-}" =~ ^[0-9a-f]{40}$ && -n "${VERSION:-}" && "${FLAVOR:-}" =~ ^(alpine|ubi9)$ ]] \
      || { echo "::error::cannot record the release: version '${VERSION:-}', flavor '${FLAVOR:-}', digest '${INDEX_DIGEST:-}', commit '${COMMIT:-}'" >&2; exit 1; }
    python3 -c 'import json, sys; json.dump(dict(zip(("schema", "repository", "version", "flavor", "index_digest", "commit"), [1] + sys.argv[2:])), open(sys.argv[1], "w"), indent=2, sort_keys=True)' \
      "$arg" "$REPO" "$VERSION" "$FLAVOR" "$INDEX_DIGEST" "$COMMIT"
    echo "recorded ${FLAVOR} ${VERSION}: ${INDEX_DIGEST} built from ${COMMIT}"
    ;;
  find)
    [[ "$arg" =~ ^[A-Za-z0-9._+-]+$ ]] || { echo "::error::'${arg}' is not an artifact name" >&2; exit 1; }
    WORK="$(mktemp -d)"
    trap 'rm -rf "${WORK:?}"' EXIT
    # Every page of the listing, one artifact per line.
    gh api --paginate "repos/${REPO}/actions/artifacts?name=${arg}&per_page=100" --jq '.artifacts[]' > "$WORK/artifacts.json"
    # Newest first: runs on the branch, from this repository, not expired.
    python3 - "$WORK/artifacts.json" "${RECORD_BRANCH:-main}" > "$WORK/runs" <<'PY'
import json, sys
arts = [a for a in map(json.loads, filter(str.strip, open(sys.argv[1]))) if not a.get("expired")]
for a in sorted(arts, key=lambda a: a.get("created_at") or "", reverse=True):
    run = a.get("workflow_run") or {}
    if run.get("head_branch") == sys.argv[2] and run.get("id") and run.get("repository_id") == run.get("head_repository_id"):
        print(run["id"])
PY
    BRANCH="${RECORD_BRANCH:-main}"
    # on_branch <commit> succeeds when the commit is on the branch: no tag
    # shares the branch's name, and the branch tip is that commit or ahead of it.
    on_branch() {
      if gh api "repos/${REPO}/git/ref/tags/${BRANCH}" > /dev/null 2> "$WORK/tag.err"; then
        echo "::error title=Release record refused::a tag named ${BRANCH} exists, so a run on ${BRANCH} cannot be told from a run on that tag; delete the tag" >&2
        return 1
      fi
      grep -q 'HTTP 404' "$WORK/tag.err" || { echo "::error::cannot check for a tag named ${BRANCH}: $(tail -1 "$WORK/tag.err")" >&2; return 1; }
      local tip status
      tip="$(gh api "repos/${REPO}/git/ref/heads/${BRANCH}" --jq .object.sha 2> /dev/null)" && [[ "$tip" =~ ^[0-9a-f]{40}$ ]] \
        || { echo "::error::cannot read refs/heads/${BRANCH}" >&2; return 1; }
      status="$(gh api "repos/${REPO}/compare/${1}...${tip}" --jq .status 2> /dev/null)" || return 1
      [[ "$status" == "ahead" || "$status" == "identical" ]]
    }
    while IFS= read -r run_id; do
      gh api "repos/${REPO}/actions/runs/${run_id}" > "$WORK/run.json"
      head_sha="$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1])).get("head_sha") or "")' "$WORK/run.json")"
      if python3 - "$WORK/run.json" "$REPO" "${RECORD_WORKFLOW:-.github/workflows/release-pipeline.yml}" "$BRANCH" <<'PY' && [[ "$head_sha" =~ ^[0-9a-f]{40}$ ]] && on_branch "$head_sha"
import json, sys
run, repo, workflow, branch = json.load(open(sys.argv[1])), *sys.argv[2:]
ok = (str(run.get("path", "")).split("@")[0] == workflow and run.get("head_branch") == branch
      and run.get("event") in ("push", "workflow_dispatch")
      and (run.get("repository") or {}).get("full_name") == repo == (run.get("head_repository") or {}).get("full_name"))
sys.exit(0 if ok else 1)
PY
      then
        echo "run-id=${run_id}" | tee -a "$OUTPUT"
        exit 0
      fi
    done < "$WORK/runs"
    echo "::error title=No release record::no run of the release workflow on ${RECORD_BRANCH:-main} holds ${arg}; without the record nothing is signed" >&2
    exit 3
    ;;
  load)
    python3 - "$arg" "$REPO" "${VERSION:?VERSION is required}" "${FLAVOR:?FLAVOR is required}" >> "$OUTPUT" <<'PY' || { echo "::error title=Release record refused::${arg} is not the record of ${FLAVOR} ${VERSION} in ${REPO}" >&2; exit 4; }
import json, re, sys
r = json.load(open(sys.argv[1]))
want = {"schema": 1, "repository": sys.argv[2], "version": sys.argv[3], "flavor": sys.argv[4]}
if any(r.get(k) != v for k, v in want.items()) or not re.fullmatch(r"sha256:[0-9a-f]{64}", str(r.get("index_digest"))) \
        or not re.fullmatch(r"[0-9a-f]{40}", str(r.get("commit"))):
    sys.exit(1)
print(f"index-digest={r['index_digest']}\ncommit={r['commit']}")
PY
    echo "release record of ${FLAVOR} ${VERSION} accepted"
    ;;
  *) echo "usage: $0 write|find|load <file or artifact name>" >&2; exit 1 ;;
esac
