#!/usr/bin/env bash
set -euo pipefail

# Static checks for the one-click templates that have no runtime of their own:
#   - app.json / heroku.yml (Heroku): container stack, Postgres addon bound as
#     DATABASE, BIFROST_CONFIG_JSON identical to deploy/config.postgres.json,
#     generated secrets, and a Dockerfile whose FROM pin matches render.yaml
#     and the DigitalOcean template;
#   - .do/deploy.template.yaml (DigitalOcean): image, DATABASE_URL binding and
#     BIFROST_CONFIG_JSON identical to the shared config;
#   - the DigitalOcean and Heroku buttons: every page that carries one points
#     at the exact template URL;
#   - every file read here is among workflow-lint.yml's pull_request paths, so
#     an edit to any of them runs this test;
#   - the Koyeb button: regenerated from deploy/koyeb/README.md's generator, its
#     BIFROST_CONFIG_B64 decodes to the shared config, and every place that
#     carries the button (README, quickstart, Koyeb guide) carries this exact URL.
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

FAILED=0
fail() { echo "FAIL: $*" >&2; FAILED=1; }

python3 - "$ROOT" <<'PY' || FAILED=1
import json, os, re, sys, base64, subprocess, tempfile, urllib.parse, pathlib
root = pathlib.Path(sys.argv[1])
failed = False
def fail(msg):
    global failed
    failed = True
    print("FAIL:", msg, file=sys.stderr)

shared = json.loads((root / "deploy/config.postgres.json").read_text())

def heroku_dockerfile_check(text):
    """Returns (tag, problems) for deploy/heroku/Dockerfile: without comments
    and blank lines it must be exactly one FROM maximhq/bifrost:vX@sha256:<index>,
    pinned by tag and digest, so the image Heroku runs is the published one and
    keeps its user."""
    instructions = [l.strip() for l in text.splitlines() if l.strip() and not l.strip().startswith("#")]
    if len(instructions) != 1:
        return None, [f"deploy/heroku/Dockerfile must hold exactly one instruction, a pinned FROM maximhq/bifrost:vX@sha256:<digest>; it holds {len(instructions)}: {instructions}"]
    m = re.fullmatch(r"FROM maximhq/bifrost:(v[0-9][0-9A-Za-z.+-]*)@sha256:[0-9a-f]{64}", instructions[0])
    if not m:
        return None, [f"deploy/heroku/Dockerfile must be a single FROM maximhq/bifrost:vX@sha256:<digest> line, pinned by tag and digest, not {instructions[0]!r}"]
    return m.group(1), []

def final_stage_user_problems(text, where):
    """Returns the problems with the user the final stage of a Dockerfile ends on.
    A user that names a variable ($VAR or ${VAR}) is refused: Docker expands it
    at build time, so it can resolve to root and the text cannot show it."""
    stages = re.split(r"^\s*FROM\s", text, flags=re.M | re.I)
    users = re.findall(r"^\s*USER\s+(\S+)", stages[-1], re.M | re.I)
    if not users:
        return [f"the final stage of {where} sets no USER, so the Heroku image would run as root"]
    if "$" in users[-1]:
        return [f"the final stage of {where} ends on USER {users[-1]}, a variable that can expand to root; use a literal non-root user"]
    if users[-1].split(":")[0] in ("0", "root"):
        return [f"the final stage of {where} ends on USER {users[-1]}, so the Heroku image would run as root"]
    return []

def release_dockerfile(root, ref, fetch=True):
    """Returns transports/Dockerfile at a release tag, or None when it cannot be
    read. A tag the checkout lacks (a shallow clone) is fetched from origin into
    a temporary repository, without blobs (--filter=blob:none --depth 1), so
    only the commit, its trees and this one file are downloaded and the
    checkout's own configuration is not changed."""
    quiet = dict(capture_output=True, text=True, env={**os.environ, "GIT_TERMINAL_PROMPT": "0"})
    result = subprocess.run(["git", "-C", str(root), "show", f"{ref}:transports/Dockerfile"], **quiet)
    if result.returncode == 0 or not fetch:
        return result.stdout if result.returncode == 0 else None
    origin = subprocess.run(["git", "-C", str(root), "remote", "get-url", "origin"], **quiet)
    if origin.returncode != 0:
        return None
    with tempfile.TemporaryDirectory() as scratch:
        steps = [
            ["git", "init", "--quiet", "--bare", scratch],
            ["git", "-C", scratch, "remote", "add", "origin", origin.stdout.strip()],
            ["git", "-C", scratch, "fetch", "--quiet", "--filter=blob:none", "--depth", "1", "origin", f"refs/tags/{ref}:refs/tags/{ref}"],
            ["git", "-C", scratch, "show", f"{ref}:transports/Dockerfile"],
        ]
        for step in steps:
            try:
                result = subprocess.run(step, timeout=120, **quiet)
            except subprocess.TimeoutExpired:
                return None
            if result.returncode != 0:
                return None
        return result.stdout

# The two checks above must refuse what they exist to refuse.
for name, text in {
    "a second stage": f"FROM maximhq/bifrost:v1.2.3@sha256:{'a' * 64}\nFROM alpine:3.23\n",
    "a USER line": f"FROM maximhq/bifrost:v1.2.3@sha256:{'a' * 64}\nUSER 0:0\n",
    "an unpinned image": "FROM maximhq/bifrost:latest\n",
    "a tag without a digest": "FROM maximhq/bifrost:v1.2.3\n",
    "a short digest": "FROM maximhq/bifrost:v1.2.3@sha256:abc\n",
    "a digest without a tag": f"FROM maximhq/bifrost@sha256:{'a' * 64}\n",
    "another image": "FROM alpine:3.23\n",
    "an empty file": "# only a comment\n",
}.items():
    if not heroku_dockerfile_check(text)[1]:
        fail(f"the Heroku Dockerfile check accepts {name}")
if heroku_dockerfile_check(f"# comment\n\nFROM maximhq/bifrost:v1.2.3@sha256:{'a' * 64}\n") != ("v1.2.3", []):
    fail("the Heroku Dockerfile check refuses a single pinned FROM under a comment")
for name, text in {
    "no USER": "FROM alpine\nUSER 1000:0\nFROM alpine\nRUN true\n",
    "USER root": "FROM alpine\nUSER root\n",
    "USER 0:0": "FROM alpine\nUSER 1000:0\nUSER 0:0\n",
    "USER ${APP_UID}:0": "FROM alpine\nARG APP_UID=0\nUSER ${APP_UID}:0\n",
    "USER $APP_UID": "FROM alpine\nARG APP_UID=0\nUSER $APP_UID\n",
    "USER 1000:$GID": "FROM alpine\nARG GID=0\nUSER 1000:$GID\n",
}.items():
    if not final_stage_user_problems(text, "a fixture"):
        fail(f"the final stage user check accepts a Dockerfile with {name}")
if final_stage_user_problems("FROM alpine\nUSER 0\nFROM alpine\nUSER 1000:0\n", "a fixture"):
    fail("the final stage user check refuses a final stage that ends on USER 1000:0")
if release_dockerfile(root, "transports/v0.0.0-no-such-release", fetch=False) is not None:
    fail("release_dockerfile returns a Dockerfile for a release tag that does not exist")

# --- Heroku ---------------------------------------------------------------
app = json.loads((root / "app.json").read_text())
if app.get("stack") != "container":
    fail(f"app.json stack is {app.get('stack')!r}, expected container")
addons = app.get("addons", [])
if not any(a.get("plan", "").startswith("heroku-postgresql:") and a.get("as") == "DATABASE" for a in addons):
    fail("app.json must attach a heroku-postgresql addon as DATABASE (the entrypoint reads DATABASE_URL)")
env = app.get("env", {})
try:
    if json.loads(env["BIFROST_CONFIG_JSON"]["value"]) != shared:
        fail("app.json BIFROST_CONFIG_JSON differs from deploy/config.postgres.json")
except Exception as e:
    fail(f"app.json BIFROST_CONFIG_JSON unusable: {e}")
for k in ("BIFROST_ENCRYPTION_KEY", "BIFROST_SETUP_TOKEN"):
    if env.get(k, {}).get("generator") != "secret":
        fail(f"app.json {k} must use generator: secret")
import yaml
heroku_yml = yaml.safe_load((root / "heroku.yml").read_text()) or {}
web = heroku_yml.get("build", {}).get("docker", {}).get("web") if isinstance(heroku_yml.get("build"), dict) else None
if not isinstance(web, str):
    fail("heroku.yml has no build.docker.web entry (Heroku only builds Dockerfiles listed there)")
else:
    dockerfile = root / web
    if not dockerfile.exists():
        fail(f"heroku.yml build.docker.web points at {web}, which does not exist")
    else:
        heroku_tag, problems = heroku_dockerfile_check(dockerfile.read_text())
        for problem in problems:
            fail(problem)
        if heroku_tag:
            # The Heroku image runs as the user the pinned image sets. That
            # image is built from transports/Dockerfile at its release tag, so
            # the final stage is read there, and in the working tree, which is
            # what later releases build. A tag the checkout lacks is fetched
            # without blobs; a release whose Dockerfile cannot be read fails.
            for problem in final_stage_user_problems((root / "transports/Dockerfile").read_text(), "transports/Dockerfile"):
                fail(problem)
            ref = f"transports/{heroku_tag}"
            tagged = release_dockerfile(root, ref)
            if tagged is None:
                fail(f"cannot read transports/Dockerfile at the release tag {ref}, so the user the pinned Heroku image runs as is unverified; fetch it with: git fetch --depth 1 origin refs/tags/{ref}:refs/tags/{ref}")
            else:
                for problem in final_stage_user_problems(tagged, f"transports/Dockerfile at {ref}"):
                    fail(problem)
            render_tag = re.search(r"maximhq/bifrost:(v[0-9][0-9A-Za-z.+-]*)", (root / "render.yaml").read_text())
            do_tag = re.search(r"^\s*tag:\s*(v[0-9][0-9A-Za-z.+-]*)\s*$", (root / ".do/deploy.template.yaml").read_text(), re.M)
            tags = {"heroku": heroku_tag, "render": render_tag.group(1) if render_tag else None, "digitalocean": do_tag.group(1) if do_tag else None}
            if len(set(tags.values())) != 1:
                fail(f"pinned tags differ across templates: {tags} (bump-deploy-image-tags.sh moves them together)")

# --- DigitalOcean ---------------------------------------------------------
do_spec = yaml.safe_load((root / ".do/deploy.template.yaml").read_text())["spec"]
svc = next((s for s in do_spec.get("services", []) if s.get("name") == "bifrost"), None)
if svc is None:
    fail(".do template has no bifrost service")
else:
    img = svc.get("image", {})
    if (img.get("registry"), img.get("repository")) != ("maximhq", "bifrost"):
        fail(f".do template image is {img}, expected maximhq/bifrost")
    envs = {e["key"]: e for e in svc.get("envs", [])}
    if not re.fullmatch(r"\$\{[a-z0-9-]+\.DATABASE_URL\}", str(envs.get("DATABASE_URL", {}).get("value", ""))):
        fail(".do template must bind DATABASE_URL from the database component")
    try:
        if json.loads(envs["BIFROST_CONFIG_JSON"]["value"]) != shared:
            fail(".do template BIFROST_CONFIG_JSON differs from deploy/config.postgres.json")
    except Exception as e:
        fail(f".do template BIFROST_CONFIG_JSON unusable: {e}")
    for k in ("BIFROST_ENCRYPTION_KEY", "BIFROST_SETUP_TOKEN"):
        if envs.get(k, {}).get("type") != "SECRET":
            fail(f".do template {k} must be a SECRET the review form asks for")
        if not str(envs.get(k, {}).get("value", "")).startswith("REPLACE_WITH_"):
            fail(f".do template {k} must be a REPLACE_WITH_ placeholder; the docs tell operators to replace values with that prefix")
    # The Enterprise CLI path copies this spec, so the docs must name the
    # placeholder the operator has to replace there.
    for rel in ("deploy/README.md", "docs/deployment-guides/platforms/digitalocean.mdx"):
        page = root / rel
        if page.exists():
            text = page.read_text()
            if "doctl apps create" in text and "`REPLACE_WITH_`" not in text:
                fail(f"{rel} describes the doctl path but does not name the REPLACE_WITH_ placeholders to replace first")

# --- Button targets -------------------------------------------------------
# Every page that carries a DigitalOcean or Heroku button must point at the
# exact template URL. Pages missing in this checkout are skipped because the
# platform guides are added one branch up the stack; at the top every page
# exists and is checked.
BUTTONS = {
    "cloud.digitalocean.com/apps/new": "https://cloud.digitalocean.com/apps/new?repo=https://github.com/maximhq/bifrost/tree/main",
    "heroku.com/deploy": "https://heroku.com/deploy?template=https://github.com/maximhq/bifrost",
}
for rel in ["README.md", "docs/quickstart/gateway/setting-up.mdx",
            "docs/deployment-guides/platforms/digitalocean.mdx", "docs/deployment-guides/platforms/heroku.mdx"]:
    path = root / rel
    if not path.exists():
        continue
    text = path.read_text()
    for marker, expected in BUTTONS.items():
        # Brackets and parentheses end a URL, so a Markdown badge image in front
        # of the link is not read as part of it.
        hits = re.findall(r'https://[^\s"\'><()\[\]]*' + re.escape(marker) + r'[^\s"\'><()\[\]]*', text)
        for hit in hits:
            if hit != expected:
                fail(f"{rel} carries a {marker} button at {hit!r}, expected {expected!r}")

# --- Workflow trigger paths -----------------------------------------------
# Every file this test reads must trigger workflow-lint.yml, which runs it;
# otherwise an edit to one of them could skip these checks.
wf = yaml.safe_load((root / ".github/workflows/workflow-lint.yml").read_text())
wf_paths = (wf.get(True) or wf.get("on"))["pull_request"]["paths"]
def triggered(rel):
    # A single "*" stands for one path segment, as in GitHub's path filters.
    def one(pat):
        if pat.endswith("/**"):
            return rel.startswith(pat[:-2])
        return re.fullmatch(re.escape(pat).replace(r"\*", "[^/]*"), rel) is not None
    return any(one(pat) for pat in wf_paths)
checked_files = ["app.json", "heroku.yml", "render.yaml", ".do/deploy.template.yaml", "deploy/config.postgres.json",
                 "deploy/koyeb/README.md", "deploy/templates.test.sh", "README.md", "docs/quickstart/gateway/setting-up.mdx",
                 "docs/deployment-guides/platforms/koyeb.mdx", "docs/deployment-guides/platforms/digitalocean.mdx",
                 "docs/deployment-guides/platforms/heroku.mdx",
                 "docs/deployment-guides/platforms/eks.mdx",
                 "docs/deployment-guides/platforms/gke.mdx",
                 "docs/deployment-guides/platforms/aks.mdx"]
for rel in checked_files:
    if (root / rel).exists() and not triggered(rel):
        fail(f"{rel} is checked by this test but does not trigger .github/workflows/workflow-lint.yml; add it to pull_request.paths")

# --- Koyeb ----------------------------------------------------------------
readme = (root / "deploy/koyeb/README.md").read_text()
gm = re.search(r"```bash\n(python3 - <<'PY'\n[\s\S]*?\nPY)\n```", readme)
if not gm:
    fail("deploy/koyeb/README.md has no python3 generator block")
else:
    out = subprocess.run(["bash", "-c", gm.group(1)], cwd=root, capture_output=True, text=True)
    if out.returncode != 0:
        fail(f"Koyeb generator failed: {out.stderr.strip()}")
    else:
        url = out.stdout.strip()
        qs = urllib.parse.parse_qs(urllib.parse.urlsplit(url).query, keep_blank_values=True)
        try:
            if json.loads(base64.b64decode(qs["env[BIFROST_CONFIG_B64]"][0])) != shared:
                fail("Koyeb BIFROST_CONFIG_B64 differs from deploy/config.postgres.json")
        except Exception as e:
            fail(f"Koyeb BIFROST_CONFIG_B64 unusable: {e}")
        for k in ("env[BIFROST_ENCRYPTION_KEY]", "env[BIFROST_SETUP_TOKEN]", "env[DATABASE_URL]"):
            if not qs.get(k, [""])[0].startswith("CHANGE_ME"):
                fail(f"Koyeb {k} must be a CHANGE_ME placeholder the review form forces users to replace")
        if qs.get("ports", [""])[0] != "8080;http;/":
            fail(f"Koyeb ports is {qs.get('ports')}, expected 8080;http;/")
        carriers = ["README.md", "docs/quickstart/gateway/setting-up.mdx", "docs/deployment-guides/platforms/koyeb.mdx", "deploy/koyeb/README.md"]
        for rel in carriers:
            path = root / rel
            if not path.exists():
                continue
            text = path.read_text()
            if "app.koyeb.com/deploy" in text and url not in text:
                fail(f"{rel} carries a Koyeb button URL that differs from the generator output; regenerate it")

# Koyeb guide must warn that a healthy deployment does not prove BOTH secret placeholders
# were replaced. A mere mention of "healthy deployment" would still pass if someone rewrote
# the warning without naming the variables or the replacement step.
koyeb_guide = root / "docs/deployment-guides/platforms/koyeb.mdx"
if koyeb_guide.exists():
    koyeb_text = koyeb_guide.read_text()
    if "healthy deployment" not in koyeb_text:
        fail("koyeb.mdx must warn that a healthy deployment does not prove the secret placeholders were replaced (matches the DigitalOcean guide warning)")
    # The warning must name both variables and instruct replacement so readers know
    # what to check even if the doc is restructured.
    warn_block = koyeb_text[koyeb_text.find("healthy deployment"):]
    if "BIFROST_ENCRYPTION_KEY" not in warn_block or "BIFROST_SETUP_TOKEN" not in warn_block:
        fail("koyeb.mdx warning must name both BIFROST_ENCRYPTION_KEY and BIFROST_SETUP_TOKEN so readers know exactly which placeholders to check")
    if "replace" not in warn_block.lower():
        fail("koyeb.mdx warning must include a replacement instruction (e.g. 'replace' or 'replaced') so readers know to substitute the CHANGE_ME values")

# DigitalOcean migration steps must mention stopping writes or Bifrost specifically
# in the same sentence or clause as pg_dump, not merely elsewhere in the doc.
# A bare search for "stop" anywhere would match unrelated phrases like
# "The service stopped unexpectedly" and not catch a missing stop-before-dump step.
do_guide = root / "docs/deployment-guides/platforms/digitalocean.mdx"
if do_guide.exists():
    do_text = do_guide.read_text()
    if "pg_dump" in do_text:
        # Find the paragraph/block that contains pg_dump and require "stop" in it.
        dump_para = ""
        for para in re.split(r"\n\n+", do_text):
            if "pg_dump" in para:
                dump_para = para
                break
        if not dump_para or "stop" not in dump_para.lower():
            fail("digitalocean.mdx migration paragraph must tell readers to stop writes (or Bifrost) before pg_dump; a 'stop' mention elsewhere in the doc is not sufficient")

# deploy/README.md must mention image_tag alongside image_repository for the AKS enterprise path.
# Terraform appends image_tag (defaults to latest) to form the image reference; an enterprise
# image imported under a different tag fails to pull when only image_repository is set.
readme = (root / "deploy/README.md").read_text()
aks_enterprise_start = readme.find("on AKS in an ACR attached with")
if aks_enterprise_start != -1:
    aks_ctx = readme[aks_enterprise_start : aks_enterprise_start + 400]
    if "image_tag" not in aks_ctx:
        fail("deploy/README.md enterprise AKS step must mention image_tag alongside image_repository; Terraform appends image_tag (defaults to latest) and an imported enterprise image tagged differently fails to pull")

# eks.mdx must warn in the ClusterIP-switch context that the switch removes the LoadBalancer
# Service and its NLB. If the user attached an ACM certificate directly to the Service's NLB,
# switching to ClusterIP deletes that NLB and the HTTPS endpoint on it. The guide must distinguish
# between (a) separate ALB/ingress carrying TLS (safe to switch) and (b) ACM on the Service's NLB
# (keep LoadBalancer, remove the HTTP listener instead).
eks_guide = root / "docs/deployment-guides/platforms/eks.mdx"
if eks_guide.exists():
    eks_text = eks_guide.read_text()
    idx = eks_text.find('service_type = "ClusterIP"')
    if idx == -1:
        idx = eks_text.find("service_type = 'ClusterIP'")
    if idx != -1:
        # Span the whole paragraph: from the first NLB mention before the ClusterIP
        # instruction to 200 chars after it, so we can check whether the guide
        # distinguishes a separate ALB/ingress (safe to switch) from an ACM cert on
        # the Service's own NLB (switch removes that NLB and its HTTPS endpoint).
        section_start = eks_text.rfind("NLB", 0, idx)
        ctx = eks_text[max(0, section_start if section_start != -1 else idx - 300) : idx + 200]
        if "NLB" in ctx and "separate" not in ctx and "independently" not in ctx:
            fail("eks.mdx ClusterIP switch instruction mentions NLB but does not clarify that the switch is safe only when a separate load balancer or ingress serves HTTPS; switching removes the Service's NLB and any ACM/HTTPS endpoint on it")

# gke.mdx must document that cluster deletion_protection must be disabled before terraform destroy.
# The google_container_cluster resource defaults deletion_protection to true, so destroy
# fails without this step.
gke_guide = root / "docs/deployment-guides/platforms/gke.mdx"
if gke_guide.exists():
    gke_text = gke_guide.read_text()
    if "terraform destroy" in gke_text and "deletion_protection" not in gke_text:
        fail("gke.mdx documents terraform destroy but does not mention deletion_protection; the google_container_cluster defaults to deletion_protection=true and destroy fails without disabling it first")

# --- Shipped image pin ----------------------------------------------------
# deploy/image-tag is the tag the deploy scripts use for a first deploy of the
# default public image. It holds one stable tag on one line, and it moves with
# the other pinned files: the one-click templates, the Fly.io config, the two
# Kubernetes example values files and the nginx compose example. All of them
# are in bump-deploy-image-tags.sh's list, so every release moves them together.
# The Fly.io config, the Kubernetes values and the compose example hold exactly
# the tag in deploy/image-tag. The one-click templates may lag behind it (they
# are bumped on the release branch), but deploy/image-tag is never older.
SEMVER_TAG = re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+")
render_m = re.search(r"maximhq/bifrost:(v[0-9][0-9A-Za-z.+-]*)", (root / "render.yaml").read_text())
render_pin = render_m.group(1) if render_m else None
pin_path = root / "deploy/image-tag"
pin = None
if not pin_path.exists():
    fail("PIN-FILE: deploy/image-tag is missing; the deploy scripts read it for a first deploy of maximhq/bifrost")
else:
    raw = pin_path.read_text()
    lines = raw.splitlines()
    if len(lines) != 1 or not raw.endswith("\n") or not SEMVER_TAG.fullmatch(lines[0]):
        fail(f"PIN-FILE: deploy/image-tag must hold exactly one line 'vX.Y.Z' and a trailing newline, got {raw!r}")
    else:
        pin = lines[0]
        if render_pin and SEMVER_TAG.fullmatch(render_pin):
            as_tuple = lambda t: tuple(int(x) for x in t[1:].split("."))
            if as_tuple(pin) < as_tuple(render_pin):
                fail(f"PIN-NOT-OLDER: deploy/image-tag pins {pin}, older than render.yaml's {render_pin}")

expected = pin or "<deploy/image-tag>"
# fly_build_tag(text): the tag of maximhq/bifrost in the image key of the
# [build] table of a fly.toml, or None. An image key in any other table is not
# the image Fly deploys.
def fly_build_tag(text):
    table = ""
    for raw_line in text.splitlines():
        entry = raw_line.split("#", 1)[0].strip()
        header = re.fullmatch(r"\[+\s*([^\]]+?)\s*\]+", entry)
        if header:
            table = header.group(1)
            continue
        m = re.fullmatch(r'image\s*=\s*"maximhq/bifrost:([^"]+)"', entry)
        if m and table == "build":
            return m.group(1)
    return None

fly_text = (root / "deploy/fly/fly.toml").read_text()
fly_tag = fly_build_tag(fly_text)
if fly_tag != expected:
    fail(f"PIN-FLY: deploy/fly/fly.toml build.image must be maximhq/bifrost:{expected}, got {fly_tag!r}")
# PIN-FLY-TABLE: the same file with the key moved out of [build] has no build image.
misplaced = fly_text.replace("[build]", "[moved]", 1).replace("[env]", "[env]\n  image = \"maximhq/bifrost:" + expected + "\"", 1)
misplaced = re.sub(r'(?m)^(\[moved\]\n)\s*image\s*=.*\n', r"\1", misplaced)
if "[build]" not in fly_text or fly_build_tag(misplaced) is not None:
    fail(f"PIN-FLY-TABLE: an image key outside [build] was read as build.image: {fly_build_tag(misplaced)!r}")
# PIN-FLY-NOTE: the comment right above [build] says the release bump moves
# the image and that --image keeps an existing app on its version.
build_at = fly_text.find("\n[build]")
note = fly_text[:build_at].splitlines()[-1] if build_at != -1 else ""
if not (note.startswith("#") and "release" in note and "--image" in note and "existing app" in note):
    fail(f"PIN-FLY-NOTE: the line above [build] in deploy/fly/fly.toml must be a comment naming the release bump and --image for an existing app, got {note!r}")

# PIN-FLY-DOCS: the manual first-deploy examples of the Fly.io guide use the
# shipped config or the shipped pin, never the latest tag.
fly_guide = (root / "docs/deployment-guides/fly.mdx").read_text()
manual = fly_guide[fly_guide.find("## Using flyctl"):]
if "deploy/fly/fly.toml" not in manual or "deploy/image-tag" not in manual:
    fail("PIN-FLY-DOCS: the manual flyctl section of fly.mdx must use deploy/fly/fly.toml or read deploy/image-tag")
if re.search(r"bifrost:latest", manual):
    fail("PIN-FLY-DOCS: the manual flyctl examples in fly.mdx deploy the latest tag")
if "blob/main/deploy/fly/fly.toml" in fly_guide:
    fail("PIN-FLY-DOCS: fly.mdx links deploy/fly/fly.toml on the main branch; name the path in the reader's clone instead")
if not triggered("docs/deployment-guides/fly.mdx"):
    fail("PIN-FLY-DOCS: docs/deployment-guides/fly.mdx does not trigger .github/workflows/workflow-lint.yml; add it to pull_request.paths")

# PIN-README: the versioning paragraph of deploy/README.md lists the Fly.io
# config and deploy/image-tag among the pinned files, not among those on latest.
versioning = (root / "deploy/README.md").read_text().split("## Versioning", 1)[-1]
pinned_part, _, latest_part = versioning.partition("default to `latest`")
pinned_sentences, _, latest_sentence = pinned_part.rpartition(". ")
for name in ("deploy/image-tag", "deploy/fly/fly.toml"):
    if name not in pinned_sentences:
        fail(f"PIN-README: deploy/README.md Versioning does not list {name} as pinned")
if not latest_part or "Fly.io" in latest_sentence:
    fail("PIN-README: deploy/README.md Versioning says the Fly.io config defaults to latest")

# PIN-WORDING: comments, test messages and the Fly.io guide state the rule a
# deploy follows, not what an earlier version did.
history = ("as " + "before", "before the " + "pin existed", "today" + "'s image", "no new " + "failure")
worded = [root / "docs/deployment-guides/fly.mdx", root / "deploy/templates.test.sh", root / "deploy/fly/fly.toml",
          *sorted(root.glob("deploy/*/deploy.sh")), *sorted(root.glob("deploy/*/deploy.test.sh")),
          *sorted(root.glob("terraform/examples/*.test.sh"))]
# Every file scanned here runs this test when it changes, the Terraform
# example tests included, whichever of them a branch carries.
for rel in [p.relative_to(root).as_posix() for p in worded] + ["terraform/examples/examples.test.sh", "terraform/examples/providers.test.sh"]:
    if not triggered(rel):
        fail(f"PIN-WORDING-PATHS: {rel} is scanned by PIN-WORDING but does not trigger .github/workflows/workflow-lint.yml; add it to pull_request.paths")
for path in worded:
    for n, text_line in enumerate(path.read_text().splitlines(), 1):
        for phrase in history:
            if phrase in text_line:
                fail(f"PIN-WORDING: {path.relative_to(root)}:{n} says {phrase!r}; state the rule instead")

for rel in ("examples/k8s/examples/values-ingress-named.yaml", "examples/k8s/examples/values-ingress-legacy.yaml"):
    vals = yaml.safe_load((root / rel).read_text()) or {}
    img = vals.get("image") or {}
    if img.get("repository") != "maximhq/bifrost":
        fail(f"PIN-K8S: {rel} image.repository is {img.get('repository')!r}, expected maximhq/bifrost")
    if str(img.get("tag")) != expected:
        fail(f"PIN-K8S: {rel} image.tag is {img.get('tag')!r}, expected {expected}")

compose_rel = "examples/configs/withnginxreverseproxy/docker-compose.yml"
compose = yaml.safe_load((root / compose_rel).read_text()) or {}
bifrost_images = {name: svc.get("image") for name, svc in (compose.get("services") or {}).items()
                  if str(svc.get("image", "")).startswith("maximhq/bifrost")}
if len(bifrost_images) != 3:
    fail(f"PIN-COMPOSE: {compose_rel} should run three Bifrost services, found {sorted(bifrost_images)}")
for name, image in bifrost_images.items():
    if image != f"maximhq/bifrost:{expected}":
        fail(f"PIN-COMPOSE: {compose_rel} service {name} runs {image!r}, expected maximhq/bifrost:{expected}")
nginx = ((compose.get("services") or {}).get("nginx") or {}).get("image")
if nginx != "nginx:alpine":
    fail(f"PIN-COMPOSE: {compose_rel} nginx image changed to {nginx!r}; only Bifrost images are pinned here")

# The Terraform examples' tfvars samples: the bump moves their commented
# "# image_tag = ..." line, and an edit to one runs this test.
tfvars_samples = sorted(p.relative_to(root).as_posix() for p in root.glob("terraform/examples/*/terraform.tfvars.example"))
if len(tfvars_samples) != 10:
    fail(f"PIN-TFVARS: expected 10 terraform/examples/*/terraform.tfvars.example files, found {len(tfvars_samples)}")

# PIN-SAME: every pin these files own holds the one value in deploy/image-tag.
owned = {"deploy/fly/fly.toml": fly_tag}
for rel in ("examples/k8s/examples/values-ingress-named.yaml", "examples/k8s/examples/values-ingress-legacy.yaml"):
    owned[rel] = str(((yaml.safe_load((root / rel).read_text()) or {}).get("image") or {}).get("tag"))
for name, image in bifrost_images.items():
    owned[f"{compose_rel} ({name})"] = str(image).split(":", 1)[-1]
# The tfvars samples show the pinned form only as a commented line.
for rel in tfvars_samples:
    m = re.search(r'^#\s*image_tag\s*=\s*"([^"]*)"', (root / rel).read_text(), re.M)
    owned[rel] = m.group(1) if m else None
differing = {k: v for k, v in owned.items() if v != pin}
if pin is None or differing:
    fail(f"PIN-SAME: deploy/image-tag holds {pin!r}; pins that differ: {differing}")

# Every pinned file is in the release bump's list.
bump = (root / ".github/workflows/scripts/bump-deploy-image-tags.sh").read_text()
files_m = re.search(r"^FILES=\(([^)]*)\)", bump, re.M)
listed = files_m.group(1).split() if files_m else []
for rel in ("render.yaml", ".do/deploy.template.yaml", "deploy/heroku/Dockerfile", "deploy/image-tag",
            "deploy/fly/fly.toml", "examples/k8s/examples/values-ingress-named.yaml",
            "examples/k8s/examples/values-ingress-legacy.yaml", compose_rel, *tfvars_samples):
    if rel not in listed:
        fail(f"PIN-BUMP-LIST: {rel} is not in the FILES list of bump-deploy-image-tags.sh, so a release would leave it behind")

# An edit to any pinned file runs this test and the bump test.
for rel in ("deploy/image-tag", "deploy/fly/fly.toml", "examples/k8s/examples/values-ingress-named.yaml",
            "examples/k8s/examples/values-ingress-legacy.yaml", compose_rel, *tfvars_samples):
    if not triggered(rel):
        fail(f"PIN-PATHS: {rel} is pinned but does not trigger .github/workflows/workflow-lint.yml; add it to pull_request.paths")

sys.exit(1 if failed else 0)
PY

if [[ $FAILED -ne 0 ]]; then
  exit 1
fi
echo "PASS: one-click templates (Heroku, DigitalOcean, Koyeb)"
