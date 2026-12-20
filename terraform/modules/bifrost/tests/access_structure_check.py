#!/usr/bin/env python3
"""Offline structural checks on who can reach what the module deploys.

Runs without terraform: it reads the .tf sources and checks the access scope
of IAM grants, the init container that prepares the data volume, the ingress
and database source ranges, and the exposure defaults of the examples. The
plan-level behaviour is covered by the .tftest.hcl runs next to this file;
these checks run anywhere python3 does.

Assumed interface of inputs the modules do not have yet (the checks naming
them fail until they exist):
  root variables.tf: gke_master_authorized_cidr (default "0.0.0.0/0"),
    ingress_cidr_enforced_by_caller (default false), image_digest (default
    null), cloud_run_allow_unauthenticated (default false), cloud_run_ingress,
    cloud_run_invoker_members, database_allow_azure_services (default true),
    database_allowed_ips (default [])
  gcp/variables.tf: gke_master_authorized_cidr, cloud_run_allow_unauthenticated,
    cloud_run_ingress, cloud_run_invoker_members
  gcp/services/cloud-run/variables.tf: allow_unauthenticated, ingress,
    invoker_members
  azure/variables.tf: database_allow_azure_services, database_allowed_ips
  kubernetes/variables.tf: allowed_cidr, ingress_cidr_enforced_by_caller

Usage: access_structure_check.py <module-dir> <examples-dir> [group ...]
Groups: access (module access scope), exposure (examples and opt-in exposure),
regression (paths that must stay as they are). No group runs all of them.
Prints one FAIL line per broken expectation and exits 1 when any failed.
"""

import os
import re
import sys

FAILURES = []

# The init container prepares the data volume for uid 1000 and the pod's
# fs_group 1000: directories 0770 and files 0660, never world access, never an
# execute bit on data files, never crossing into another filesystem.
INIT_COMMAND = (
    "chown -R 1000:1000 /app/data"
    " && find /app/data -xdev -type d -exec chmod 0770 {} +"
    " && find /app/data -xdev -type f -exec chmod 0660 {} +"
)
INIT_IMAGE = re.compile(r"^busybox:[A-Za-z0-9._-]+@sha256:[0-9a-f]{64}$")
INIT_MODULES = [
    "aws/services/eks/main.tf",
    "gcp/services/gke/main.tf",
    "azure/services/aks/main.tf",
    "kubernetes/main.tf",
]


def fail(check_id, message):
    FAILURES.append(f"FAIL: {check_id}: {message}")


def read(path):
    """Reads a file without its comments: a .tf file without its line and
    /* */ block comments, any other file without line comments and without
    the block comments of its hcl and terraform code fences, so prose such as
    a /app/data/* path is kept."""
    with open(path, encoding="utf-8") as handle:
        text = handle.read()
    if path.endswith(".tf"):
        return strip_comments(text, block_comments=True)
    return strip_fenced_block_comments(strip_comments(text))


def strip_comments(text, block_comments=False):
    """Removes # and // line comments outside string literals and, with
    block_comments, /* */ comments outside string literals and line comments.
    A block comment keeps its newlines, so line positions do not move. A
    string literal ends at the end of its line, as Terraform's do."""
    out = []
    in_string = False
    in_block = False
    in_line = False
    i = 0
    while i < len(text):
        ch = text[i]
        if ch == "\n":
            in_string = in_line = False
            out.append(ch)
        elif in_block:
            if text.startswith("*/", i):
                in_block = False
                i += 1
        elif in_line:
            pass
        elif in_string and ch == "\\":
            out.append(text[i : i + 2])
            i += 1
        elif ch == '"':
            in_string = not in_string
            out.append(ch)
        elif in_string:
            out.append(ch)
        elif ch == "#" or text.startswith("//", i):
            in_line = True
        elif block_comments and text.startswith("/*", i):
            in_block = True
            i += 1
        else:
            out.append(ch)
        i += 1
    return "".join(out)


def strip_fenced_block_comments(text):
    """Removes /* */ comments inside ```hcl and ```terraform code fences."""
    parts = re.split(r"(^```(?:hcl|terraform)[^\n]*\n.*?^```)", text, flags=re.M | re.S)
    return "".join(strip_comments(p, block_comments=True) if n % 2 else p for n, p in enumerate(parts))


def block(text, header):
    """Returns the body of the first block whose header matches, or None."""
    match = re.search(header + r"\s*\{", text)
    if not match:
        return None
    depth = 0
    start = match.end() - 1
    in_string = False
    i = start
    while i < len(text):
        ch = text[i]
        if ch == "\\" and in_string:
            i += 2
            continue
        if ch == '"':
            in_string = not in_string
        elif not in_string:
            if ch == "{":
                depth += 1
            elif ch == "}":
                depth -= 1
                if depth == 0:
                    return text[start + 1 : i]
        i += 1
    return None


def blocks(text, header):
    """Returns every block body whose header matches."""
    found = []
    for match in re.finditer(header + r"\s*\{", text):
        body = block(text[match.start() :], header)
        if body is not None:
            found.append(body)
    return found


def resource(text, kind, name):
    return block(text, rf'resource\s+"{kind}"\s+"{name}"')


def module_call(text, name):
    return block(text, rf'module\s+"{name}"')


def variable(text, name):
    return block(text, rf'variable\s+"{name}"')


def default_of(var_body):
    if var_body is None:
        return None
    match = re.search(r"^\s*default\s*=\s*(.+?)\s*$", var_body, re.MULTILINE)
    return match.group(1) if match else None


def attribute(body, name):
    if body is None:
        return None
    match = re.search(rf"^\s*{name}\s*=\s*(.+?)\s*$", body, re.MULTILINE)
    return match.group(1) if match else None


def init_block_hardened(block):
    """True when a documented init container security context (the text after
    run_as_user = 0) keeps the module's hardening."""
    return (bool(re.search(r"^\s*allow_privilege_escalation\s*=\s*false\s*$", block, re.M))
            and bool(re.search(r"^\s*read_only_root_filesystem\s*=\s*true\s*$", block, re.M))
            and bool(re.search(r'^\s*drop\s*=\s*\["ALL"\]\s*$', block, re.M))
            and bool(re.search(r'^\s*add\s*=\s*\["CHOWN", "DAC_OVERRIDE", "FOWNER"\]\s*$', block, re.M)))


def keeps_fs_group(text):
    """True when a module's pods keep fs_group = 1000."""
    return bool(re.search(r"^\s*fs_group\s*=\s*1000\s*$", text, re.M))


def init_runs_as_root(text):
    """True when a module's init container runs as uid 0."""
    return bool(re.search(r"^\s*run_as_user\s*=\s*0\s*$", text, re.M))


INIT_HEADER = r'(?:\binit_container|dynamic\s+"init_container")'


def init_container_problems(text):
    """Lists what is wrong with the init containers in text: none found, one
    without a security_context, or one whose context does not run as uid 0
    with the module's hardening. Every init container is checked on its own."""
    containers = blocks(text, INIT_HEADER)
    if not containers:
        return ["no init container found"]
    problems = []
    for number, container in enumerate(containers, 1):
        context = block(container, r"\bsecurity_context")
        if context is None:
            problems.append(f"init container {number} has no security_context")
        elif not init_runs_as_root(context):
            problems.append(f"init container {number} does not run as uid 0")
        elif not init_block_hardened(context):
            problems.append(f"init container {number} does not drop all capabilities but CHOWN, DAC_OVERRIDE and FOWNER, refuse privilege escalation and keep a read-only root filesystem")
    return problems


def deployment_init_problems(text):
    """Lists the init container problems of every kubernetes_deployment in
    text, so a deployment that loses its init container or its context fails."""
    deployments = blocks(text, r'resource\s+"kubernetes_deployment"\s+"[^"]+"')
    if not deployments:
        return ["no kubernetes_deployment found"]
    problems = []
    for number, deployment in enumerate(deployments, 1):
        found = init_container_problems(deployment)
        problems += [f"deployment {number}: {p}" for p in found]
        if not found and len(blocks(deployment, INIT_HEADER)) != 1:
            problems.append(f"deployment {number} has more than one init container")
    return problems


HARDENED_SAMPLE = """
  run_as_user                = 0
  allow_privilege_escalation = false
  read_only_root_filesystem  = true
  capabilities {
    drop = ["ALL"]
    add  = ["CHOWN", "DAC_OVERRIDE", "FOWNER"]
  }"""


def check_selfcheck(mod, examples):
    """The predicates above accept the module's own forms and refuse near misses."""
    cases = [
        ("init_block_hardened", init_block_hardened, HARDENED_SAMPLE, True),
        ("init_block_hardened", init_block_hardened, HARDENED_SAMPLE.replace('drop = ["ALL"]', "drop = []"), False),
        ("init_block_hardened", init_block_hardened, HARDENED_SAMPLE.replace('    drop = ["ALL"]\n', ""), False),
        ("keeps_fs_group", keeps_fs_group, "      fs_group               = 1000\n", True),
        ("keeps_fs_group", keeps_fs_group, "      fs_group = 10000\n", False),
        ("init_runs_as_root", init_runs_as_root, "            run_as_user                = 0\n", True),
        ("init_runs_as_root", init_runs_as_root, "            run_as_user = 0 + 1000\n", False),
    ]
    container = "init_container {\n  name = \"fix-permissions\"\n  security_context {" + HARDENED_SAMPLE + "\n  }\n}\n"
    bare = "init_container {\n  name = \"fix-permissions\"\n}\n"
    two = 'resource "kubernetes_deployment" "a" {\n' + container + '}\nresource "kubernetes_deployment" "b" {\n' + container + "}\n"
    cases += [
        ("init_container_problems is empty", lambda t: not init_container_problems(t), container, True),
        ("init_container_problems is empty", lambda t: not init_container_problems(t), container + bare, False),
        ("init_container_problems is empty", lambda t: not init_container_problems(t), container.replace("init_container {", 'dynamic "init_container" {\n  content {') + "}\n", True),
        ("init_container_problems is empty", lambda t: not init_container_problems(t), "locals {}\n", False),
        ("deployment_init_problems is empty", lambda t: not deployment_init_problems(t), two, True),
        ("deployment_init_problems is empty", lambda t: not deployment_init_problems(t), two.replace(container, bare, 1), False),
        ("deployment_init_problems is empty", lambda t: not deployment_init_problems(t), two.replace(container, "", 1), False),
    ]
    # Comments never count: a context whose hardening sits in a /* */ block,
    # a # or // line comment fails once read; a /* inside a string is kept.
    commented = container.replace("  allow_privilege_escalation", "  /*\n  allow_privilege_escalation").replace("  }\n  }\n}\n", "  }\n  */\n  }\n}\n")
    tf_checks = lambda t: not init_container_problems(strip_comments(t, block_comments=True))
    cases += [
        ("init_container_problems of the read text is empty", tf_checks, container, True),
        ("init_container_problems of the read text is empty", tf_checks, commented, False),
        ("init_container_problems of the read text is empty", tf_checks, container.replace("  read_only_root_filesystem", "  # read_only_root_filesystem"), False),
        ("init_container_problems of the read text is empty", tf_checks, container.replace("    drop =", "    // drop ="), False),
        ("init_container_problems of the read text is empty", tf_checks, container.replace("  run_as_user", "  /* run_as_user = 1000 */ run_as_user"), True),
        ("strip_comments keeps a /* inside a string", lambda t: strip_comments(t, block_comments=True) == t, 'values = ["/*"]\nname = "a#b//c"\n', True),
        ("strip_comments ends a block comment at */", lambda t: strip_comments(t, block_comments=True) == "a = 1\n\n\nb = 2\n", "a = 1\n/* x = 3\ny = 4 */\nb = 2\n", True),
        ("a guide's hcl fence is read without its block comments",
         lambda t: not deployment_init_problems(strip_fenced_block_comments(strip_comments(t))),
         "Prose keeps /app/data/* paths.\n```hcl\n" + two.replace(container, commented, 1) + "```\n", False),
        ("a guide's hcl fence is read without its block comments",
         lambda t: not deployment_init_problems(strip_fenced_block_comments(strip_comments(t))),
         "Prose keeps /app/data/* paths.\n```hcl\n" + two + "```\n", True),
        ("prose outside a code fence keeps /*", lambda t: "/app/data/* paths" in strip_fenced_block_comments(t), "Prose keeps /app/data/* paths.\n```hcl\na = 1\n```\n", True),
    ]
    for name, predicate, sample, want in cases:
        if predicate(sample) != want:
            fail("TF-SELFCHECK", f"{name} returns {not want} for {sample.strip()[:60]!r}, expected {want}")


def check_access(mod, examples):
    gcp_main = read(os.path.join(mod, "gcp/main.tf"))

    # Secret Manager access is granted on each secret Cloud Run reads, never
    # on the whole project, and the GKE path gets no Secret Manager grant.
    for body in blocks(gcp_main, r'resource\s+"google_project_iam_member"\s+"[^"]+"'):
        if "secretmanager.secretAccessor" in body:
            fail(
                "TF-SECRET-IAM-NOT-PROJECT",
                "gcp/main.tf grants roles/secretmanager.secretAccessor on the whole project; grant it on each secret instead",
            )
            break
    secret_grants = blocks(
        gcp_main, r'resource\s+"google_secret_manager_secret_iam_member"\s+"[^"]+"'
    )
    if not secret_grants:
        fail(
            "TF-SECRET-IAM-PER-SECRET",
            "gcp/main.tf has no google_secret_manager_secret_iam_member; Cloud Run needs secretAccessor on each secret it references",
        )
    for body in secret_grants:
        if "secretmanager.secretAccessor" not in body:
            fail("TF-SECRET-IAM-PER-SECRET", "a secret-level grant in gcp/main.tf is not roles/secretmanager.secretAccessor")
        count = attribute(body, "count") or ""
        if "cloud_run" not in count and "cloud-run" not in count:
            fail(
                "TF-SECRET-IAM-CLOUD-RUN-ONLY",
                f"a secret-level grant in gcp/main.tf is not limited to Cloud Run (count = {count or 'unset'}); GKE reads its values from the Kubernetes Secret",
            )
    cloud_run_call = module_call(gcp_main, "cloud_run") or ""
    depends = re.search(r"depends_on\s*=\s*\[(.*?)\]", cloud_run_call, re.DOTALL)
    grant_names = re.findall(r'resource\s+"google_secret_manager_secret_iam_member"\s+"([^"]+)"', gcp_main)
    listed = set(re.findall(r"google_secret_manager_secret_iam_member\.([A-Za-z0-9_-]+)", depends.group(1) if depends else ""))
    for name in grant_names:
        if name not in listed:
            fail(
                "TF-SECRET-IAM-BEFORE-REVISION",
                f"module \"cloud_run\" in gcp/main.tf must depend on google_secret_manager_secret_iam_member.{name} so the first revision can read that secret",
            )
    for body in secret_grants:
        target = attribute(body, "secret_id") or ""
        if not re.fullmatch(r"google_secret_manager_secret\.[A-Za-z0-9_]+(\[0\])?\.secret_id", target):
            fail("TF-SECRET-IAM-PER-SECRET", f"a secret-level grant targets {target or 'nothing'}, not a secret this module creates")

    # roles/cloudsql.client is bound to the one instance the module creates.
    sql_client = resource(gcp_main, "google_project_iam_member", "bifrost_cloudsql_client")
    condition = block(sql_client or "", r"condition")
    if condition is None:
        fail(
            "TF-CLOUDSQL-CLIENT-SCOPED",
            "google_project_iam_member.bifrost_cloudsql_client has no IAM condition; it grants cloudsql.client on every instance in the project",
        )
    else:
        expression = attribute(condition, "expression") or ""
        if "sqladmin.googleapis.com" not in expression or "google_sql_database_instance.bifrost" not in expression:
            fail(
                "TF-CLOUDSQL-CLIENT-SCOPED",
                f"the cloudsql.client condition must name the module's instance and sqladmin.googleapis.com, got: {expression}",
            )

    # The init container runs a digest-pinned image, the same one in every
    # module, with modes that give no world access.
    digests = {}
    for rel in INIT_MODULES:
        text = read(os.path.join(mod, rel))
        images = re.findall(r'image\s*=\s*"(busybox[^"]*)"', text)
        if not images:
            fail("TF-INIT-IMAGE-DIGEST", f"{rel}: no busybox init container image found")
        for image in images:
            if not INIT_IMAGE.match(image):
                fail("TF-INIT-IMAGE-DIGEST", f"{rel}: init container image {image} is not pinned to a sha256 digest")
            digests[rel] = image
        commands = re.findall(r'command\s*=\s*\[\s*"sh"\s*,\s*"-c"\s*,\s*"([^"]*)"\s*\]', text)
        init_commands = [c for c in commands if "/app/data" in c]
        if not init_commands:
            fail("TF-INIT-COMMAND", f"{rel}: no init container command on /app/data found")
        for command in init_commands:
            if command != INIT_COMMAND:
                fail("TF-INIT-COMMAND", f"{rel}: init container command is '{command}', expected '{INIT_COMMAND}'")
    for rel in INIT_MODULES:
        for problem in init_container_problems(read(os.path.join(mod, rel))):
            fail("TF-INIT-HARDENING", f"{rel}: {problem}")
    if len(set(digests.values())) > 1:
        fail("TF-INIT-IMAGE-SAME", f"the init container image differs between modules: {sorted(set(digests.values()))}")

    # The EKS ALB applies allowed_cidr through inbound-cidrs.
    eks_main = read(os.path.join(mod, "aws/services/eks/main.tf"))
    ingress = resource(eks_main, "kubernetes_ingress_v1", "bifrost") or ""
    if "alb.ingress.kubernetes.io/inbound-cidrs" not in ingress or not re.search(r"var\.allowed_cidr|local\.allowed_cidr_block", ingress):
        fail(
            "TF-EKS-ALB-INBOUND-CIDRS",
            "aws/services/eks/main.tf ingress must set alb.ingress.kubernetes.io/inbound-cidrs from var.allowed_cidr when it is narrower than 0.0.0.0/0",
        )

    # allowed_cidr reaches the generic kubernetes module.
    root_main = read(os.path.join(mod, "main.tf"))
    root_vars = read(os.path.join(mod, "variables.tf"))
    k8s_vars = read(os.path.join(mod, "kubernetes/variables.tf"))
    k8s_main = read(os.path.join(mod, "kubernetes/main.tf"))
    k8s_call = module_call(root_main, "kubernetes") or ""
    if attribute(k8s_call, "allowed_cidr") != "var.allowed_cidr":
        fail("TF-K8S-ALLOWED-CIDR-PASSED", "module \"kubernetes\" in main.tf must pass allowed_cidr = var.allowed_cidr")
    if attribute(k8s_call, "ingress_cidr_enforced_by_caller") != "var.ingress_cidr_enforced_by_caller":
        fail(
            "TF-K8S-ALLOWED-CIDR-PASSED",
            "module \"kubernetes\" in main.tf must pass ingress_cidr_enforced_by_caller = var.ingress_cidr_enforced_by_caller",
        )
    for name, want in (("allowed_cidr", '"0.0.0.0/0"'), ("ingress_cidr_enforced_by_caller", "false")):
        if default_of(variable(k8s_vars, name)) != want:
            fail("TF-K8S-ALLOWED-CIDR-INPUT", f"kubernetes/variables.tf: variable \"{name}\" must exist with default {want}")
    if default_of(variable(root_vars, "ingress_cidr_enforced_by_caller")) != "false":
        fail("TF-K8S-ALLOWED-CIDR-INPUT", "variables.tf: variable \"ingress_cidr_enforced_by_caller\" must exist with default false")
    k8s_ingress = resource(k8s_main, "kubernetes_ingress_v1", "bifrost") or ""
    if "nginx.ingress.kubernetes.io/whitelist-source-range" not in k8s_ingress:
        fail(
            "TF-K8S-NGINX-ALLOWLIST",
            "kubernetes/main.tf ingress must set nginx.ingress.kubernetes.io/whitelist-source-range from allowed_cidr for nginx classes",
        )
    precondition = block(k8s_ingress, r"precondition") or ""
    if "ingress_annotations" not in precondition or "ingress_cidr_enforced_by_caller" not in precondition:
        fail(
            "TF-K8S-OTHER-CLASS-FAILS",
            "kubernetes/main.tf ingress needs a precondition that fails a narrow allowed_cidr on a non-nginx class, with a message naming ingress_annotations and ingress_cidr_enforced_by_caller",
        )

    # The caller-enforcement opt-out reaches every target that applies
    # allowed_cidr to an Ingress or a load balancer.
    calls = (
        ("main.tf", root_main, ("aws", "gcp", "azure", "kubernetes")),
        ("aws/main.tf", read(os.path.join(mod, "aws/main.tf")), ("eks",)),
        ("gcp/main.tf", read(os.path.join(mod, "gcp/main.tf")), ("gke",)),
        ("azure/main.tf", read(os.path.join(mod, "azure/main.tf")), ("aks",)),
    )
    for rel, text, names in calls:
        for name in names:
            if attribute(module_call(text, name) or "", "ingress_cidr_enforced_by_caller") != "var.ingress_cidr_enforced_by_caller":
                fail("TF-INGRESS-ENFORCED-PASSED", f"module \"{name}\" in {rel} must pass ingress_cidr_enforced_by_caller = var.ingress_cidr_enforced_by_caller")
    for rel in ("aws/variables.tf", "aws/services/eks/variables.tf", "azure/variables.tf", "azure/services/aks/variables.tf"):
        if default_of(variable(read(os.path.join(mod, rel)), "ingress_cidr_enforced_by_caller")) != "false":
            fail("TF-INGRESS-ENFORCED-PASSED", f"{rel}: variable \"ingress_cidr_enforced_by_caller\" must exist with default false")

    # allowed_cidr says what it does on Cloud Run, and that the ingress-nginx
    # allowlist trusts the address the controller reports, so forwarded
    # headers from the internet must not be trusted.
    readme = read(os.path.join(mod, "README.md"))
    root_desc = variable(root_vars, "allowed_cidr") or ""
    if "Cloud Run" not in root_desc:
        fail("TF-CLOUD-RUN-CIDR", "variables.tf: the allowed_cidr description must say what it does on Cloud Run")
    for rel, text in (("variables.tf", root_desc), ("kubernetes/variables.tf", variable(k8s_vars, "allowed_cidr") or ""), ("README.md", readme)):
        if "forwarded" not in text.lower():
            fail("TF-ALLOWLIST-FORWARDED", f"{rel}: must say that the ingress-nginx allowlist is only as strong as the controller's real-IP settings and that forwarded headers from the internet must not be trusted")

    # A plan error in gcp/main.tf names only Cloud Run inputs that exist on
    # this branch, and the existing-deployment section says what the next plan
    # does to a Cloud Run stack with a narrow range.
    gcp_vars_text = read(os.path.join(mod, "gcp/variables.tf"))
    for message in re.findall(r'error_message\s*=\s*"((?:[^"\\]|\\.)*)"', gcp_main):
        for name in sorted(set(re.findall(r"\bcloud_run_[a-z_]+", message))):
            if variable(gcp_vars_text, name) is None:
                fail("TF-NAMED-INPUTS-EXIST", f"gcp/main.tf names {name} in a plan error, but gcp/variables.tf declares no such variable")
    existing = readme[readme.find("now also reaches the Ingress"):readme.find("Apply in a quiet period", readme.find("now also reaches the Ingress"))]
    if "Cloud Run" not in existing or "ingress_cidr_enforced_by_caller" not in existing:
        fail("TF-README-CLOUD-RUN-UPGRADE", "README.md: the list of what the next apply does to an existing deployment must name the Cloud Run plan failure and ingress_cidr_enforced_by_caller")

    # The ECS row says caller security groups are the caller's to restrict.
    ecs_row = next((l for l in readme.splitlines() if l.startswith("| ECS |")), "")
    if "existing_security_group_ids" not in ecs_row:
        fail("TF-ECS-CALLER-GROUPS", "README.md: the ECS row must say that with existing_security_group_ids the module writes no rule and the caller restricts those groups")

    # Cloud Run guidance: only a load balancer in front enforces a range, and
    # only with the service's ingress limited to internal and Cloud Load
    # Balancing so the run.app URL cannot bypass it; ingress and invoker IAM
    # do not filter by source address.
    cr_texts = [("gcp/main.tf", " ".join(m for m in re.findall(r'error_message\s*=\s*"((?:[^"\\]|\\.)*)"', gcp_main) if "Cloud Run" in m)),
                ("README.md", next((l for l in readme.splitlines() if l.startswith("| Cloud Run |")), ""))]
    for rel, text in cr_texts:
        if "internal" not in text or "Cloud Load Balancing" not in text or "source address" not in text or "internal sources" not in text:
            fail("TF-CLOUD-RUN-LB-ONLY", f"{rel}: Cloud Run guidance must say that only a load balancer in front enforces a range, with ingress limited to internal and Cloud Load Balancing, and that ingress and invoker IAM do not filter by source address")

    # The 403 recovery step sets the flag only once another control enforces the range.
    recovery = next((l for l in readme.splitlines() if "answers 403 to every request" in l), "")
    if "only once" not in recovery:
        fail("TF-403-RECOVERY", "README.md: the 403 recovery step must say to set ingress_cidr_enforced_by_caller only once another control enforces the range")

    # The k8s guide's init containers carry the same hardening as the modules.
    guide = read(os.path.join(mod, "../../../docs/deployment-guides/k8s.mdx"))
    for problem in deployment_init_problems(guide):
        fail("TF-DOCS-INIT-HARDENING", f"docs/deployment-guides/k8s.mdx: {problem}; every deployment has one init container that drops all capabilities but CHOWN, DAC_OVERRIDE and FOWNER, refuses privilege escalation and keeps a read-only root filesystem")

    # The guide's volume notes state the modes the init container sets.
    notes = [l for l in guide.splitlines() if l.startswith("**Volume Permissions**")]
    if not notes or any("0770" not in l or "0660" not in l or "755" in l for l in notes):
        fail("TF-DOCS-VOLUME-MODES", "docs/deployment-guides/k8s.mdx: every Volume Permissions note must state directories 0770 and files 0660")

    # The README names only Cloud Run inputs that exist on this branch.
    for name in sorted(set(re.findall(r"\bcloud_run_[a-z_]+", readme))):
        if variable(root_vars, name) is None:
            fail("TF-NAMED-INPUTS-EXIST", f"README.md names {name}, but variables.tf declares no such variable")

    # The ACI plan warning says a gateway in front leaves the public container
    # group reachable, and names the deployment that enforces allowed_cidr.
    aci_check = block(read(os.path.join(mod, "azure/main.tf")), r'check\s+"allowed_cidr_on_aci"') or ""
    if "stays reachable directly" not in aci_check or "AKS" not in aci_check:
        fail("TF-ACI-WARNING", "check \"allowed_cidr_on_aci\" must say that a gateway in front leaves the public address reachable directly, and name AKS")

    # The generic Kubernetes example forwards the Ingress range inputs.
    k8s_example = read(os.path.join(examples, "kubernetes", "main.tf"))
    for name in ("allowed_cidr", "ingress_cidr_enforced_by_caller"):
        if attribute(module_call(k8s_example, "bifrost") or "", name) != f"var.{name}":
            fail("TF-EX-K8S-INGRESS-RANGE", f"examples/kubernetes/main.tf must pass {name} = var.{name} to the module")

    # The GKE Ingress cannot be narrowed by the module, so a narrow range on it
    # fails at plan unless the caller enforces it.
    gke_main = read(os.path.join(mod, "gcp/services/gke/main.tf"))
    gke_ingress = resource(gke_main, "kubernetes_ingress_v1", "bifrost") or ""
    gke_pre = block(gke_ingress, r"precondition") or ""
    if "allowed_cidr" not in gke_pre or "ingress_cidr_enforced_by_caller" not in gke_pre or "Cloud Armor" not in gke_pre:
        fail("TF-GKE-INGRESS-RANGE", "the GKE Ingress needs a precondition on allowed_cidr and ingress_cidr_enforced_by_caller whose message names Cloud Armor")

    # The GKE control-plane range can be set from the root module.
    gcp_vars = read(os.path.join(mod, "gcp/variables.tf"))
    for rel, text in (("variables.tf", root_vars), ("gcp/variables.tf", gcp_vars)):
        if default_of(variable(text, "gke_master_authorized_cidr")) != '"0.0.0.0/0"':
            fail("TF-GKE-MASTER-CIDR-INPUT", f"{rel}: variable \"gke_master_authorized_cidr\" must exist with default \"0.0.0.0/0\"")
    if attribute(module_call(root_main, "gcp") or "", "gke_master_authorized_cidr") != "var.gke_master_authorized_cidr":
        fail("TF-GKE-MASTER-CIDR-PASSED", "module \"gcp\" in main.tf must pass gke_master_authorized_cidr")
    if attribute(module_call(gcp_main, "gke") or "", "master_authorized_cidr") != "var.gke_master_authorized_cidr":
        fail("TF-GKE-MASTER-CIDR-PASSED", "module \"gke\" in gcp/main.tf must pass master_authorized_cidr = var.gke_master_authorized_cidr")

    # The database admits the module's subnets, not the whole VPC.
    aws_main = read(os.path.join(mod, "aws/main.tf"))
    for match in re.finditer(r'resource\s+"aws_vpc_security_group_ingress_rule"\s+"([^"]+)"', aws_main):
        body = block(aws_main[match.start() :], r'resource\s+"aws_vpc_security_group_ingress_rule"\s+"' + match.group(1) + '"') or ""
        if "5432" not in body:
            continue
        cidr = attribute(body, "cidr_ipv4") or ""
        if re.search(r"aws_vpc\.this\[0\]\.cidr_block|data\.aws_vpc\.existing\[0\]\.cidr_block", cidr):
            fail(
                "TF-DB-INGRESS-MODULE-SUBNETS",
                f"aws/main.tf {match.group(1)} admits PostgreSQL from the whole VPC ({cidr}); use the module-created subnet CIDRs",
            )


def check_exposure(mod, examples):
    # Anonymous Cloud Run access is only as safe as Bifrost's own inference
    # check, and the invoker inputs never point allAuthenticatedUsers at the
    # allUsers flag.
    repo = os.path.join(mod, "../../..")
    cloud_run_texts = ["terraform/modules/bifrost/README.md", "terraform/modules/bifrost/variables.tf",
                       "terraform/modules/bifrost/gcp/variables.tf", "terraform/modules/bifrost/gcp/services/cloud-run/variables.tf",
                       "terraform/modules/bifrost/tests/root_access_inputs.tftest.hcl",
                       "terraform/examples/gcp-cloud-run-postgres/variables.tf", "terraform/examples/gcp-cloud-run-postgres/README.md",
                       "deploy/gcp/deploy.sh"]
    for rel in cloud_run_texts:
        raw = open(os.path.join(repo, rel)).read()
        for line in raw.splitlines():
            if re.search(r"Bifrost (still )?authenticates (its|these)", line) and "enforce_auth_on_inference" not in line:
                fail("TF-CLOUDRUN-AUTH-CONDITION", f"{rel}: a claim that Bifrost authenticates anonymous Cloud Run callers must name enforce_auth_on_inference: {line.strip()[:90]}")
        if re.search(r"for public access|allAuthenticatedUsers, which cloud_run_allow_unauthenticated grants|use `cloud_run_allow_unauthenticated`", raw):
            fail("TF-INVOKER-NO-STEER", f"{rel}: the invoker inputs must say that cloud_run_allow_unauthenticated grants allUsers and that callers are named instead")
    deploy_gcp = open(os.path.join(repo, "deploy/gcp/deploy.sh")).read()
    if "authenticates its callers." in deploy_gcp.split("\n#\n", 1)[0]:
        fail("TF-CLOUDRUN-AUTH-CONDITION", "deploy/gcp/deploy.sh: the header must name enforce_auth_on_inference")

    gke = open(os.path.join(repo, "docs/deployment-guides/platforms/gke.mdx")).read()
    expose = next((p for p in gke.split("\n\n") if p.startswith("**To expose Bifrost:**")), "")
    if "cannot be combined" in expose or "fully programmed" not in expose or "redirectToHttps" not in expose:
        fail("TF-DOCS-GKE-ALLOW-HTTP", "docs/deployment-guides/platforms/gke.mdx: disable HTTP with allow-http once the load balancer is fully programmed, and offer redirectToHttps as the redirect alternative")

    # ACI is public-only and has no input that promises a private network.
    aci_vars = read(os.path.join(mod, "azure/services/aci/variables.tf"))
    if variable(aci_vars, "subnet_ids") is not None:
        fail("TF-ACI-NO-SUBNET-INPUT", "azure/services/aci/variables.tf still declares subnet_ids, which the container group never uses")
    azure_main = read(os.path.join(mod, "azure/main.tf"))
    if attribute(module_call(azure_main, "aci") or "", "subnet_ids") is not None:
        fail("TF-ACI-NO-SUBNET-INPUT", "module \"aci\" in azure/main.tf still passes subnet_ids")

    # The Azure-wide PostgreSQL firewall rule can be turned off, and named
    # addresses can be allowed instead.
    azure_vars = read(os.path.join(mod, "azure/variables.tf"))
    root_vars = read(os.path.join(mod, "variables.tf"))
    root_main = read(os.path.join(mod, "main.tf"))
    for rel, text in (("variables.tf", root_vars), ("azure/variables.tf", azure_vars)):
        if default_of(variable(text, "database_allow_azure_services")) != "true":
            fail("TF-AZ-DB-FIREWALL-INPUT", f"{rel}: variable \"database_allow_azure_services\" must exist with default true")
        if default_of(variable(text, "database_allowed_ips")) != "[]":
            fail("TF-AZ-DB-FIREWALL-INPUT", f"{rel}: variable \"database_allowed_ips\" must exist with default []")
    rule = resource(azure_main, "azurerm_postgresql_flexible_server_firewall_rule", "azure_services") or ""
    if "var.database_allow_azure_services" not in (attribute(rule, "count") or ""):
        fail("TF-AZ-DB-FIREWALL-OPTOUT", "the allow-azure-services firewall rule count must follow var.database_allow_azure_services")
    azure_call = module_call(root_main, "azure") or ""
    for name in ("database_allow_azure_services", "database_allowed_ips"):
        if attribute(azure_call, name) != f"var.{name}":
            fail("TF-AZ-DB-FIREWALL-PASSED", f"module \"azure\" in main.tf must pass {name}")

    # Anonymous Cloud Run access is its own opt-in, not a side effect of
    # create_load_balancer.
    cr_main = read(os.path.join(mod, "gcp/services/cloud-run/main.tf"))
    cr_vars = read(os.path.join(mod, "gcp/services/cloud-run/variables.tf"))
    public = resource(cr_main, "google_cloud_run_v2_service_iam_member", "public_access") or ""
    count = attribute(public, "count") or ""
    if "create_load_balancer" in count or "allow_unauthenticated" not in count:
        fail("TF-CLOUDRUN-ANON-OPTIN", f"the allUsers invoker grant must follow allow_unauthenticated, not create_load_balancer (count = {count})")
    if default_of(variable(cr_vars, "allow_unauthenticated")) != "false":
        fail("TF-CLOUDRUN-ANON-OPTIN", "gcp/services/cloud-run/variables.tf: variable \"allow_unauthenticated\" must exist with default false")
    service = resource(cr_main, "google_cloud_run_v2_service", "bifrost") or ""
    if attribute(service, "ingress") != "var.ingress":
        fail("TF-CLOUDRUN-INGRESS", "google_cloud_run_v2_service.bifrost must set ingress = var.ingress")
    if "var.invoker_members" not in cr_main:
        fail("TF-CLOUDRUN-INVOKERS", "gcp/services/cloud-run/main.tf must grant roles/run.invoker to var.invoker_members")
    gcp_vars = read(os.path.join(mod, "gcp/variables.tf"))
    for rel, text in (("variables.tf", root_vars), ("gcp/variables.tf", gcp_vars)):
        if default_of(variable(text, "cloud_run_allow_unauthenticated")) != "false":
            fail("TF-CLOUDRUN-ANON-OPTIN", f"{rel}: variable \"cloud_run_allow_unauthenticated\" must exist with default false")
        for name in ("cloud_run_ingress", "cloud_run_invoker_members"):
            if variable(text, name) is None:
                fail("TF-CLOUDRUN-INPUTS", f"{rel}: variable \"{name}\" is missing")

    # image_digest pins the image and wins over the tag.
    if default_of(variable(root_vars, "image_digest")) != "null":
        fail("TF-IMAGE-DIGEST-INPUT", "variables.tf: variable \"image_digest\" must exist with default null")
    locals_text = "\n".join(blocks(root_main, r"locals"))
    image_local = re.search(r"^\s*image\s*=\s*(.+)$", locals_text, re.MULTILINE)
    if not image_local or "image_digest" not in image_local.group(1):
        fail("TF-IMAGE-DIGEST-WINS", "local.image in main.tf must use var.image_digest when it is set")

    # Kubernetes examples default to ClusterIP with no public ingress.
    for name in ("aws-eks-postgres", "azure-aks-postgres", "gcp-gke-postgres"):
        text = read(os.path.join(examples, name, "variables.tf"))
        if default_of(variable(text, "service_type")) != '"ClusterIP"':
            fail("TF-EX-CLUSTERIP", f"{name}: service_type default is {default_of(variable(text, 'service_type'))}, expected \"ClusterIP\"")
    for name in ("azure-aks", "gcp-gke"):
        text = read(os.path.join(examples, name, "variables.tf"))
        if default_of(variable(text, "create_load_balancer")) != "false":
            fail("TF-EX-NO-PUBLIC-INGRESS", f"{name}: create_load_balancer default is {default_of(variable(text, 'create_load_balancer'))}, expected false")

    # The Cloud Run one-click example opts in to anonymous access explicitly:
    # set to true, or forwarded from an example variable that defaults to true.
    cr_example = read(os.path.join(examples, "gcp-cloud-run-postgres", "main.tf"))
    cr_vars = read(os.path.join(examples, "gcp-cloud-run-postgres", "variables.tf"))
    literal = re.search(r"^\s*cloud_run_allow_unauthenticated\s*=\s*true\s*$", cr_example, re.MULTILINE)
    forwarded = re.search(r"^\s*cloud_run_allow_unauthenticated\s*=\s*var\.cloud_run_allow_unauthenticated\s*$", cr_example, re.MULTILINE) \
        and default_of(variable(cr_vars, "cloud_run_allow_unauthenticated")) == "true"
    if not (literal or forwarded):
        fail("TF-EX-CLOUDRUN-OPTIN", "gcp-cloud-run-postgres/main.tf must set cloud_run_allow_unauthenticated = true, or forward a variable that defaults to true")

    docs = os.path.join(mod, "../../../docs/deployment-guides/platforms")
    # Markdown is read as it is: read() strips # and // comments, which would cut http:// links.
    guides = {n: open(os.path.join(docs, f"{n}.mdx"), encoding="utf-8").read() for n in ("gke", "aks", "eks")}
    # The guides say how a browser reaches the loopback port-forward from a
    # cloud shell, and how to run it on your own computer instead.
    for n, needles in (("gke", ("Web Preview", "gcloud container clusters get-credentials")),
                       ("aks", ("web preview", "az aks get-credentials")),
                       ("eks", ("AWS CloudShell", "aws eks update-kubeconfig"))):
        reach = next((p for p in guides[n].split("\n\n") if p.startswith("**Reaching the dashboard:**")), "")
        missing = [x for x in needles if x not in reach]
        if missing:
            fail("TF-DOCS-CLOUDSHELL", f"docs/deployment-guides/platforms/{n}.mdx: the dashboard steps must name {', '.join(missing)}")
    # Switching to an Enterprise tag clears or replaces a digest pin.
    for n in ("gke", "aks"):
        enterprise = [p for p in guides[n].split("\n\n") if p.startswith("**Enterprise:**") and "image_tag" in p]
        if not enterprise or any("image_digest" not in p for p in enterprise):
            fail("TF-DOCS-ENTERPRISE-DIGEST", f"docs/deployment-guides/platforms/{n}.mdx: the Enterprise steps must clear image_digest or set the Enterprise digest")
    aks_readme = read(os.path.join(examples, "azure-aks", "README.md"))
    if "or a controller that sees node addresses) the plan fails" in aks_readme:
        fail("TF-EX-AKS-TAG-ONLY", "examples/azure-aks/README.md: only a service tag fails the plan; a controller that sees node addresses is an operator check")
    aks_lb = variable(read(os.path.join(examples, "azure-aks", "variables.tf")), "create_load_balancer") or ""
    if "external IP" in aks_lb or "Ingress" not in aks_lb:
        fail("TF-EX-AKS-LB-DESC", "examples/azure-aks/variables.tf: create_load_balancer removes the Bifrost Ingress, not an external IP")
    mod_readme = read(os.path.join(mod, "README.md"))
    az_row = next((l for l in mod_readme.splitlines() if l.startswith("| `database_allow_azure_services` |")), "")
    if "ACI" not in az_row:
        fail("TF-AZ-EGRESS", "README.md: database_allow_azure_services must say that ACI has no fixed outbound address")
    for rel, body in (("terraform/README.md", read(os.path.join(mod, "../../README.md"))), ("README.md", mod_readme)):
        line = next((l for l in body.splitlines() if "plain HTTP" in l and "TLS" in l), "")
        if "Cloud Run" not in line or "ecs_enable_https" not in line:
            fail("TF-HTTPS-FRONTENDS", f"{rel}: the plain-HTTP note must name the Cloud Run HTTPS URL and the ECS HTTPS listener (ecs_enable_https)")

    # With the Cloud Run access inputs present, the plan error for a narrow
    # allowed_cidr on Cloud Run names them.
    gcp_main_text = read(os.path.join(mod, "gcp/main.tf"))
    cr_messages = [m for m in re.findall(r'error_message\s*=\s*"((?:[^"\\]|\\.)*)"', gcp_main_text) if "Cloud Run" in m]
    if not any("cloud_run_ingress" in m and "cloud_run_invoker_members" in m for m in cr_messages):
        fail("TF-CLOUDRUN-MESSAGE-INPUTS", "the Cloud Run plan error in gcp/main.tf must name cloud_run_ingress and cloud_run_invoker_members")

    # Every example can take a digest.
    for name in sorted(os.listdir(examples)):
        path = os.path.join(examples, name, "variables.tf")
        if not os.path.isfile(path):
            continue
        if default_of(variable(read(path), "image_digest")) != "null":
            fail("TF-EX-IMAGE-DIGEST", f"{name}: variable \"image_digest\" must exist with default null")


def check_regression(mod, examples):
    gcp_main = read(os.path.join(mod, "gcp/main.tf"))
    writer = resource(gcp_main, "google_project_iam_member", "bifrost_log_writer") or ""
    if "roles/logging.logWriter" not in writer:
        fail("TF-REG-LOG-WRITER", "the service account keeps its project-level roles/logging.logWriter grant")

    for rel in INIT_MODULES:
        text = read(os.path.join(mod, rel))
        if not keeps_fs_group(text):
            fail("TF-REG-FS-GROUP", f"{rel}: pods keep fs_group = 1000")
        if not init_runs_as_root(text):
            fail("TF-REG-INIT-ROOT", f"{rel}: the init container still runs as root to chown the volume")

    aws_main = read(os.path.join(mod, "aws/main.tf"))
    subnet_rule = resource(aws_main, "aws_vpc_security_group_ingress_rule", "database_from_subnet") or ""
    if "each.value.cidr_block" not in subnet_rule:
        fail("TF-REG-DB-CALLER-SUBNETS", "caller-managed subnets keep one PostgreSQL rule per subnet CIDR")

    gke_vars = read(os.path.join(mod, "gcp/services/gke/variables.tf"))
    if default_of(variable(gke_vars, "master_authorized_cidr")) != '"0.0.0.0/0"':
        fail("TF-REG-GKE-MASTER-DEFAULT", "the GKE control plane default range stays 0.0.0.0/0")

    root_vars = read(os.path.join(mod, "variables.tf"))
    if default_of(variable(root_vars, "image_tag")) != '"latest"':
        fail("TF-REG-IMAGE-TAG-DEFAULT", "the image_tag default stays latest")
    if default_of(variable(root_vars, "allowed_cidr")) != '"0.0.0.0/0"':
        fail("TF-REG-ALLOWED-CIDR-DEFAULT", "the allowed_cidr default stays 0.0.0.0/0")

    azure_main = read(os.path.join(mod, "azure/main.tf"))
    if attribute(module_call(azure_main, "aks") or "", "subnet_ids") is None:
        fail("TF-REG-AKS-SUBNETS", "module \"aks\" in azure/main.tf keeps its subnet_ids")

    k8s_example = read(os.path.join(examples, "kubernetes", "variables.tf"))
    if default_of(variable(k8s_example, "create_load_balancer")) != "false":
        fail("TF-REG-EX-K8S-NO-INGRESS", "the generic kubernetes example keeps create_load_balancer = false")


def main():
    if len(sys.argv) < 3:
        print(__doc__.strip().splitlines()[-4], file=sys.stderr)
        return 2
    mod, examples = sys.argv[1], sys.argv[2]
    groups = sys.argv[3:] or ["access", "regression"]
    for group in groups:
        {"access": check_access, "exposure": check_exposure, "regression": check_regression, "selfcheck": check_selfcheck}[group](mod, examples)
    for line in FAILURES:
        print(line)
    return 1 if FAILURES else 0


if __name__ == "__main__":
    sys.exit(main())
