#!/usr/bin/env python3
"""Provider preflight for tests/nested_plan.test.sh.

A provider configured inside a nested module cannot be replaced by a
mock_provider, and a provider with no mock would be configured for real. This
script reads the Terraform files the tests will load, block by block, and
refuses both before any plan starts.

Usage:
  nested_plan_preflight.py strip <dir>
      Removes every provider block from the .tf files of <dir> (the scratch
      copy of the root module) and prints how many it removed. Refuses when
      <dir> or one of its .tf entries is a symlink or not a regular file, and
      writes each rewritten file as a new file. Also refuses a <dir> whose
      path goes through a symlink.
  nested_plan_preflight.py tree <root>
      Refuses (exit 1) the private scratch tree at <root> unless its path has
      no symlink component, it is owned by the caller and not writable by
      others, and everything below it is a directory or a regular file.
  nested_plan_preflight.py copy <root> <relative path> <destination>
      Copies the regular file <root>/<relative path> to the new file
      <destination>, opening each directory on the way and the file itself
      without following a link; refuses (exit 1) a link or a special file.
  nested_plan_preflight.py check --declared <a,b,...> <dir> <test file>...
      <dir> is the directory `terraform test` runs in. For each test file it
      follows the module calls from <dir> and from every run block's module
      source, and fails (exit 1) when a module reached through a module call
      configures a provider, when a provider the modules use has no
      mock_provider in that test file, when a mock_provider has an alias or a
      run block sets providers (either can leave runs on a provider
      configuration no mock replaced), or when a used provider is not among
      the --declared ones (the providers the scratch override declares).
Exit codes: 0 safe to plan, 1 refused, 2 usage or unreadable input.
"""
import os
import re
import stat
import sys
import tempfile


def blocks(text):
    """Yields (type, labels, start, end, body) for every top-level block of an
    HCL document. Comments, strings and heredocs are skipped, so a block header
    is found whatever its indentation and never inside quoted text."""
    i, n, depth = 0, len(text), 0
    header_start = None
    words = []
    body_start = None
    while i < n:
        c = text[i]
        two = text[i : i + 2]
        if c == "#" or two == "//":
            i = text.find("\n", i)
            i = n if i < 0 else i
            continue
        if two == "/*":
            j = text.find("*/", i + 2)
            i = n if j < 0 else j + 2
            continue
        if two == "<<":
            m = re.match(r"<<-?\s*([A-Za-z_][A-Za-z0-9_]*)[ \t]*\n", text[i:])
            if m:
                end = re.search(r"\n[ \t]*" + re.escape(m.group(1)) + r"[ \t]*(?=\n|$)", text[i + m.end() - 1 :])
                i = n if not end else i + m.end() - 1 + end.end()
                continue
        if c == '"':
            j, interpolation = i + 1, 0
            while j < n:
                if text[j] == "\\":
                    j += 2
                    continue
                if text[j : j + 2] in ("${", "%{"):
                    interpolation += 1
                    j += 2
                    continue
                if interpolation and text[j] == "}":
                    interpolation -= 1
                elif not interpolation and text[j] == '"':
                    break
                j += 1
            if depth == 0 and header_start is not None:
                words.append(("label", text[i + 1 : j]))
            i = j + 1
            continue
        if depth == 0:
            m = re.match(r"[A-Za-z_][A-Za-z0-9_-]*", text[i:])
            if m:
                if header_start is None or (words and words[-1][0] == "newline"):
                    header_start, words = i, []
                words.append(("word", m.group(0)))
                i += m.end()
                continue
            if c == "\n" and header_start is not None:
                words.append(("newline", ""))
            elif c == "{" and header_start is not None and words and words[0][0] == "word":
                body_start = i + 1
            elif c not in " \t\r\n{":
                header_start, words = None, []
        if c in "{[(":
            depth += 1
        elif c in "}])":
            depth -= 1
            if depth == 0 and c == "}" and body_start is not None:
                kinds = [w for w in words if w[0] != "newline"]
                yield kinds[0][1], [w[1] for w in kinds[1:]], header_start, i + 1, text[body_start:i]
                header_start, words, body_start = None, [], None
        i += 1


def assigns(body, name):
    """Reports whether a block body sets the argument <name> itself (not inside
    a nested block, a comment or a string)."""
    stripped, i, n, depth = [], 0, len(body), 0
    while i < n:
        c, two = body[i], body[i : i + 2]
        if c == "#" or two == "//":
            j = body.find("\n", i)
            i = n if j < 0 else j
            continue
        if two == "/*":
            j = body.find("*/", i + 2)
            i = n if j < 0 else j + 2
            continue
        if c == '"':
            j = i + 1
            while j < n and body[j] != '"':
                j += 2 if body[j] == "\\" else 1
            i = j + 1
            continue
        if c in "{[(":
            depth += 1
        elif c in "}])":
            depth -= 1
        elif depth == 0:
            stripped.append(c)
        i += 1
    return re.search(r"(?m)^\s*" + re.escape(name) + r"\s*=", "".join(stripped)) is not None


def tf_files(directory):
    """Returns the Terraform files of one module directory."""
    try:
        names = sorted(os.listdir(directory))
    except OSError as err:
        raise SystemExit(f"ERROR: cannot read {directory}: {err}")
    json_files = [f for f in names if f.endswith(".tf.json")]
    if json_files:
        raise SystemExit(f"ERROR: {directory} holds JSON configuration ({json_files[0]}), which this check does not read")
    return [os.path.join(directory, f) for f in names if f.endswith(".tf")]


def read(path):
    """Returns the text of a regular file, opened without following a link.

    Stops with a setup error when the path is a symlink, not a regular file or
    unreadable.
    """
    return read_regular(path)[0]


def module_facts(directory):
    """Returns (provider blocks, providers used, module sources) of a module."""
    configured, used, sources = [], set(), []
    for path in tf_files(directory):
        for kind, labels, _, _, body in blocks(read(path)):
            if kind == "provider" and labels:
                configured.append((labels[0], path))
                used.add(labels[0])
            elif kind in ("resource", "data", "ephemeral") and labels:
                if labels[0] != "terraform_data":
                    used.add(labels[0].split("_", 1)[0])
            elif kind == "module":
                m = re.search(r'(?m)^\s*source\s*=\s*"([^"]*)"', body)
                if not m:
                    raise SystemExit(f"ERROR: a module block in {path} has no literal source")
                sources.append((m.group(1), path))
    return configured, used, sources


def resolved_path_problem(path):
    """Returns why path is not a plain absolute path, or None.

    Every ancestor and the path itself must be real directories: the path is
    absolute and equal to its resolved form, so no component is a symlink.
    """
    if not os.path.isabs(path):
        return f"{path} is not an absolute path"
    if os.path.realpath(path) != os.path.normpath(path):
        return f"{path} goes through a symlink ({os.path.realpath(path)}); use the resolved path"
    return None


def tree_problems(root):
    """Returns why the private tree at root is unsafe to write into, if it is.

    root must be a plain absolute path (no symlink in any ancestor), a
    directory owned by the caller that no other user can write, and every
    entry below it a directory or a regular file: no symlink, no special file.
    Entries are checked with lstat and never opened or followed.
    """
    problem = resolved_path_problem(root)
    if problem:
        return [problem]
    try:
        info = os.lstat(root)
    except OSError as err:
        raise SystemExit(f"ERROR: cannot read {root}: {err}")
    if not stat.S_ISDIR(info.st_mode):
        return [f"{root} is not a directory"]
    problems = []
    if hasattr(os, "getuid") and info.st_uid != os.getuid():
        problems.append(f"{root} is not owned by the current user")
    if info.st_mode & 0o022:
        problems.append(f"{root} can be written by other users (mode {stat.S_IMODE(info.st_mode):o})")
    pending = [root]
    while pending:
        current = pending.pop()
        try:
            entries = list(os.scandir(current))
        except OSError as err:
            raise SystemExit(f"ERROR: cannot read {current}: {err}")
        for entry in entries:
            mode = entry.stat(follow_symlinks=False).st_mode
            if stat.S_ISLNK(mode):
                problems.append(f"{entry.path} is a symlink")
            elif stat.S_ISDIR(mode):
                pending.append(entry.path)
            elif not stat.S_ISREG(mode):
                problems.append(f"{entry.path} is not a regular file or directory")
    return sorted(problems)


def tree(root):
    """Refuses (exit 1) a private tree that tree_problems finds unsafe."""
    problems = tree_problems(root)
    for problem in problems:
        print(f"REFUSED: {problem}", file=sys.stderr)
    return 1 if problems else 0


def strip_targets(directory):
    """Returns the .tf files strip may rewrite, or the reasons it refuses.

    The directory must be a real directory, not a symlink, and every .tf entry
    in it a regular file, not a symlink or a special file, so a rewrite can
    only land inside the scratch tree. Entries are checked with lstat and are
    never opened here, so a named pipe cannot block the run.
    """
    try:
        info = os.lstat(directory)
    except OSError as err:
        raise SystemExit(f"ERROR: cannot read {directory}: {err}")
    if not stat.S_ISLNK(info.st_mode):
        problem = resolved_path_problem(os.path.abspath(directory))
        if problem:
            return [], [problem]
    if stat.S_ISLNK(info.st_mode):
        return [], [f"{directory} is a symlink; strip only rewrites a real directory"]
    if not stat.S_ISDIR(info.st_mode):
        return [], [f"{directory} is not a directory"]
    paths, problems = [], []
    for path in tf_files(directory):
        try:
            mode = os.lstat(path).st_mode
        except OSError as err:
            raise SystemExit(f"ERROR: cannot read {path}: {err}")
        if stat.S_ISLNK(mode):
            problems.append(f"{path} is a symlink; strip does not follow links out of the tree")
        elif not stat.S_ISREG(mode):
            problems.append(f"{path} is not a regular file")
        else:
            paths.append(path)
    return paths, problems


def read_regular(path):
    """Returns the text and mode of a regular file, opened without following a link."""
    flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    try:
        fd = os.open(path, flags)
    except OSError as err:
        raise SystemExit(f"ERROR: cannot read {path}: {err}")
    with os.fdopen(fd) as handle:
        info = os.fstat(handle.fileno())
        if not stat.S_ISREG(info.st_mode):
            raise SystemExit(f"ERROR: {path} is not a regular file")
        return handle.read(), stat.S_IMODE(info.st_mode)


def write_fresh(path, text, mode):
    """Replaces path with a new file holding text, keeping its mode.

    The text goes to a new file in the same directory, which then takes the
    old name, so a hard link to the old file elsewhere keeps its content.
    """
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path) or ".", prefix=".strip-", suffix=".tmp")
    try:
        with os.fdopen(fd, "w") as handle:
            handle.write(text)
        os.chmod(tmp, mode)
        os.replace(tmp, path)
    except BaseException:
        if os.path.exists(tmp):
            os.unlink(tmp)
        raise


def copy_regular(root, relative, destination):
    """Copies root/relative to a new file, refusing a link anywhere on the way.

    root is the trusted starting directory. Each directory below it and the
    file itself are opened relative to the one before, without following a
    link, so a linked directory or file stops the copy; the file is checked to
    be regular on its open descriptor, and the destination must not exist yet.
    """
    nofollow = getattr(os, "O_NOFOLLOW", 0)
    parts = [p for p in relative.split("/") if p not in ("", ".")]
    if not parts or ".." in parts:
        print(f"REFUSED: {relative} must be a plain relative path below {root}", file=sys.stderr)
        return 1
    source = os.path.join(root, *parts)
    dir_fd = os.open(root, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0))
    try:
        for part in parts[:-1]:
            try:
                next_fd = os.open(part, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | nofollow, dir_fd=dir_fd)
            except OSError as err:
                print(f"REFUSED: {source}: {part} cannot be opened as a directory ({err.strerror}); a linked directory is refused", file=sys.stderr)
                return 1
            os.close(dir_fd)
            dir_fd = next_fd
        try:
            fd = os.open(parts[-1], os.O_RDONLY | nofollow | getattr(os, "O_NONBLOCK", 0), dir_fd=dir_fd)
        except OSError as err:
            print(f"REFUSED: {source} cannot be opened as a regular file ({err.strerror}); a symlink is refused", file=sys.stderr)
            return 1
    finally:
        os.close(dir_fd)
    with os.fdopen(fd, "rb") as handle:
        if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
            print(f"REFUSED: {source} is not a regular file", file=sys.stderr)
            return 1
        data = handle.read()
    out = os.open(destination, os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0), 0o644)
    with os.fdopen(out, "wb") as handle:
        handle.write(data)
    return 0


def strip(directory):
    """Removes the provider blocks of one module directory.

    Refuses (exit 1, nothing rewritten) when the directory or one of its .tf
    entries is a symlink or not a regular file.
    """
    paths, problems = strip_targets(directory)
    if problems:
        for problem in problems:
            print(f"REFUSED: {problem}", file=sys.stderr)
        return 1
    removed = 0
    for path in paths:
        text, mode = read_regular(path)
        spans = [(start, end) for kind, _, start, end, _ in blocks(text) if kind == "provider"]
        for start, end in reversed(spans):
            line_start = text.rfind("\n", 0, start) + 1
            if end < len(text) and text[end] == "\n":
                end += 1
            text = text[:line_start] + text[end:]
            removed += 1
        if spans:
            write_fresh(path, text, mode)
    print(removed)
    return 0


def check(declared, directory, test_files):
    """Checks every test file against the modules its runs load."""
    problems = []
    for test_file in test_files:
        mocks, targets = set(), {os.path.normpath(directory)}
        for kind, labels, _, _, body in blocks(read(test_file)):
            if kind == "mock_provider" and labels:
                if assigns(body, "alias"):
                    problems.append(
                        f"{test_file}: mock_provider \"{labels[0]}\" has an alias; an aliased mock does not replace the "
                        "default provider configuration the runs use, so it is not accepted"
                    )
                    continue
                mocks.add(labels[0])
            elif kind == "provider":
                problems.append(f"{test_file} configures provider {labels[0] if labels else '?'}; only mock_provider is allowed")
            elif kind == "run":
                if assigns(body, "providers"):
                    name = labels[0] if labels else "?"
                    problems.append(
                        f"{test_file}: run \"{name}\" sets providers; a run that remaps providers can leave the "
                        "mocked default configuration, so it is not accepted"
                    )
                for inner, _, _, _, inner_body in blocks(body):
                    if inner == "module":
                        m = re.search(r'(?m)^\s*source\s*=\s*"([^"]*)"', inner_body)
                        if not m or not m.group(1).startswith("."):
                            problems.append(f"{test_file}: a run block's module source is not a local path")
                        else:
                            targets.add(os.path.normpath(os.path.join(directory, m.group(1))))
        used, seen, todo = set(), set(), [(t, False) for t in sorted(targets)]
        while todo:
            module_dir, nested = todo.pop()
            if (module_dir, nested) in seen:
                continue
            seen.add((module_dir, nested))
            configured, module_used, sources = module_facts(module_dir)
            used |= module_used
            if nested:
                for name, path in configured:
                    problems.append(
                        f"{path} configures provider {name} inside a module that is loaded through a module call; "
                        "a mock cannot replace it, so a plan would configure the real provider"
                    )
            for source, path in sources:
                if not source.startswith("."):
                    problems.append(f"{path}: module source {source!r} is not a local path")
                    continue
                todo.append((os.path.normpath(os.path.join(module_dir, source)), True))
        for name in sorted(used - mocks):
            problems.append(f"{test_file} has no mock_provider \"{name}\", which the modules it loads use")
        for name in sorted(used - declared):
            problems.append(f"provider {name} is used by the modules {test_file} loads but the scratch override does not declare it")
    for problem in sorted(set(problems)):
        print(f"REFUSED: {problem}", file=sys.stderr)
    return 1 if problems else 0


def main(argv):
    """Runs one subcommand."""
    if len(argv) == 3 and argv[1] == "strip":
        return strip(argv[2])
    if len(argv) == 3 and argv[1] == "tree":
        return tree(argv[2])
    if len(argv) == 5 and argv[1] == "copy":
        return copy_regular(argv[2], argv[3], argv[4])
    if len(argv) >= 6 and argv[1] == "check" and argv[2] == "--declared":
        return check(set(argv[3].split(",")), argv[4], argv[5:])
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
