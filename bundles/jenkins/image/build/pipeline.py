#!/usr/bin/env python3
"""The repository's .hatchyard/pipeline.yaml, read strictly.

  pipeline.py plan <srcdir> <repo>                 one line per build to start:
                                                   component<TAB>dockerfile<TAB>context<TAB>app
                                                   (nothing for on_push: audit-only)
  pipeline.py resolve <srcdir> <dockerfile> <ctx>  the dockerfile and context to build,
                                                   validated; the file fills in what is not passed

The file is a tiny subset of YAML (scalars, one list of components); anything
else, and every unknown key, is refused. Nothing from the repository is run.
"""
import os
import re
import sys

FILE = ".hatchyard/pipeline.yaml"
MAX_COMPONENTS = 5
TOP = {"on_push", "dockerfile", "context", "components"}
COMP = {"name", "dockerfile", "context", "app"}
ON_PUSH = ("build+scan+deploy", "audit-only")
NAME = re.compile(r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
PATH = re.compile(r"^[A-Za-z0-9._/-]+$")
DEFAULT_DOCKERFILE, DEFAULT_CONTEXT = "Dockerfile", "."


class Refused(Exception):
    pass


def scalar(raw, where):
    v = raw.strip()
    if not v:
        raise Refused(f"{where}: a value is missing")
    if v[0] in "'\"":
        if len(v) < 2 or v[-1] != v[0] or v[0] in v[1:-1]:
            raise Refused(f"{where}: a quoted value must be closed and hold no quote")
        return v[1:-1]
    v = re.split(r"\s+#", v, maxsplit=1)[0].strip()
    if not v or v[0] in "{}[]&*!|>%@`#,?":
        raise Refused(f"{where}: only plain or quoted text is allowed")
    return v


def keyvalue(body, allowed, where):
    key, sep, rest = body.partition(":")
    if not sep or not re.fullmatch(r"[a-z_]+", key):
        raise Refused(f"{where}: expected key: value")
    if key not in allowed:
        raise Refused(f"{where}: unknown key {key!r} (allowed: {', '.join(sorted(allowed))})")
    return key, rest


def parse(text):
    top, comps, cur, in_list = {}, [], None, False
    for n, line in enumerate(text.splitlines(), 1):
        where = f"{FILE} line {n}"
        if "\t" in line:
            raise Refused(f"{where}: tabs are not allowed")
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        indent = len(line) - len(line.lstrip(" "))
        body = line.strip()
        if indent == 0:
            key, rest = keyvalue(body, TOP, where)
            if key in top:
                raise Refused(f"{where}: {key} is given twice")
            if key == "components":
                if rest.split("#")[0].strip():
                    raise Refused(f"{where}: components is a list; put its items on the lines below")
                top[key], in_list, cur = comps, True, None
            else:
                top[key], in_list, cur = scalar(rest, where), False, None
            continue
        if not in_list:
            raise Refused(f"{where}: unexpected indented line")
        if body.startswith("- "):
            cur = {}
            comps.append(cur)
            body = body[2:].strip()
        elif cur is None:
            raise Refused(f"{where}: a component starts with '- '")
        key, rest = keyvalue(body, COMP, where)
        if key in cur:
            raise Refused(f"{where}: {key} is given twice")
        cur[key] = scalar(rest, where)
    return top


def check_path(value, label, is_dir, src):
    if not value or not PATH.fullmatch(value):
        raise Refused(f"{label} {value!r}: use a relative path of letters, digits, . _ - /")
    if value.startswith("/"):
        raise Refused(f"{label} {value!r} must be relative to the repository, not absolute")
    if ".." in value.split("/"):
        raise Refused(f"{label} {value!r} must not contain ..")
    full = os.path.join(src, value)
    if not (os.path.isdir(full) if is_dir else os.path.isfile(full)):
        raise Refused(f"{label} {value!r} does not exist in the repository")
    return value


def load(src):
    path = os.path.join(src, FILE)
    if not os.path.isfile(path):
        return {}
    with open(path, encoding="utf-8") as f:
        return parse(f.read(64 << 10))


def plan(src, repo):
    cfg = load(src)
    on_push = cfg.get("on_push", ON_PUSH[0])
    if on_push not in ON_PUSH:
        raise Refused(f"on_push {on_push!r} must be one of: {', '.join(ON_PUSH)}")
    if on_push == "audit-only":
        return []
    comps = cfg.get("components")
    if comps is None:
        rows = [("", cfg.get("dockerfile", DEFAULT_DOCKERFILE), cfg.get("context", DEFAULT_CONTEXT), "")]
    else:
        if "dockerfile" in cfg or "context" in cfg:
            raise Refused("give either dockerfile/context or components, not both")
        if not comps:
            raise Refused("components is empty")
        if len(comps) > MAX_COMPONENTS:
            raise Refused(f"at most {MAX_COMPONENTS} components, got {len(comps)}")
        repo_name = repo.rsplit("/", 1)[-1].lower()
        rows, seen = [], set()
        for c in comps:
            name = c.get("name", "")
            if not NAME.fullmatch(name) or len(name) > 30:
                raise Refused(f"component name {name!r} must be lower-case letters, digits and -, at most 30")
            if name in seen:
                raise Refused(f"component {name!r} is listed twice")
            seen.add(name)
            multi = len(comps) > 1
            app = c.get("app") or (f"{repo_name}-{name}" if multi else "")
            if app and (not NAME.fullmatch(app) or len(app) > 63):
                raise Refused(f"app {app!r} must be an ArgoCD application name")
            rows.append((name if multi else "", c.get("dockerfile", DEFAULT_DOCKERFILE), c.get("context", DEFAULT_CONTEXT), app))
    for _, d, c, _ in rows:
        check_path(d, "dockerfile", False, src)
        check_path(c, "context", True, src)
    return rows


def resolve(src, dockerfile, context):
    # The defaults mean "not passed": the file may set those.
    if dockerfile in ("", DEFAULT_DOCKERFILE) or context in ("", DEFAULT_CONTEXT):
        cfg = load(src)
        if dockerfile in ("", DEFAULT_DOCKERFILE):
            dockerfile = cfg.get("dockerfile", DEFAULT_DOCKERFILE)
        if context in ("", DEFAULT_CONTEXT):
            context = cfg.get("context", DEFAULT_CONTEXT)
    return check_path(dockerfile, "dockerfile", False, src), check_path(context, "context", True, src)


def main(argv):
    try:
        if len(argv) == 3 and argv[0] == "plan":
            for row in plan(argv[1], argv[2]):
                print("\t".join(row))
        elif len(argv) == 4 and argv[0] == "resolve":
            print("\t".join(resolve(argv[1], argv[2], argv[3])))
        else:
            raise Refused("usage: pipeline.py plan <srcdir> <repo> | resolve <srcdir> <dockerfile> <context>")
    except Refused as e:
        print(f"pipeline: {e}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
