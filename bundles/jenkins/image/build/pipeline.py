#!/usr/bin/env python3
"""The repository's .hatchyard/pipeline.yaml, read strictly.

  pipeline.py plan <srcdir> <repo>                 one line per build to start:
                                                   component<TAB>dockerfile<TAB>context
                                                   (nothing for on_push: audit-only)
  pipeline.py resolve <srcdir> <dockerfile> <ctx>  the dockerfile and context to build,
                                                   validated; the file fills in what is not passed
  pipeline.py appname <org/repo> [component]       the ArgoCD application this repository deploys to
  pipeline.py image <org/repo> [component]         the repository's image name in the registry
  pipeline.py check-app <app.json> <org/repo> <app>  refuse an application that is not this repository's;
                                                   prints namespace<TAB>deployed commit

The file is a tiny subset of YAML (scalars, one list of components); anything
else, and every unknown key, is refused. Nothing from the repository is run.
"""
import hashlib
import json
import os
import re
import sys

FILE = ".hatchyard/pipeline.yaml"
MAX_COMPONENTS = 5
TOP = {"on_push", "dockerfile", "context", "components"}
COMP = {"name", "dockerfile", "context"}
ANNOTATION = "hatchyard.dev/source-repo"
DEPLOYED = "hatchyard.dev/deployed-sha"
REPO = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$")
# Names and namespaces of the stack itself: never a deploy target.
PLATFORM = {"gitea", "argocd", "argo-rollouts", "rollouts", "jenkins", "registry", "traefik", "cert-manager",
            "default", "hatchyard", "vault", "monitoring", "uptime-kuma"}
PLATFORM_PREFIX = ("kube-", "hatchyard", "argocd", "argo-", "gitea", "jenkins", "traefik", "cert-manager")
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
    if key == "app":
        raise Refused(f"{where}: app is not configurable; the application is always <org>-<repo>[-<component>]")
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
    image_repository(repo)  # refuses a repository name that cannot be mapped one to one
    cfg = load(src)
    on_push = cfg.get("on_push", ON_PUSH[0])
    if on_push not in ON_PUSH:
        raise Refused(f"on_push {on_push!r} must be one of: {', '.join(ON_PUSH)}")
    if on_push == "audit-only":
        return []
    comps = cfg.get("components")
    if comps is None:
        rows = [("", cfg.get("dockerfile", DEFAULT_DOCKERFILE), cfg.get("context", DEFAULT_CONTEXT))]
    else:
        if "dockerfile" in cfg or "context" in cfg:
            raise Refused("give either dockerfile/context or components, not both")
        if not comps:
            raise Refused("components is empty")
        if len(comps) > MAX_COMPONENTS:
            raise Refused(f"at most {MAX_COMPONENTS} components, got {len(comps)}")
        rows, seen = [], set()
        for c in comps:
            name = c.get("name", "")
            if not NAME.fullmatch(name) or len(name) > 30:
                raise Refused(f"component name {name!r} must be lower-case letters, digits and -, at most 30")
            if name in seen:
                raise Refused(f"component {name!r} is listed twice")
            seen.add(name)
            multi = len(comps) > 1
            rows.append((name if multi else "", c.get("dockerfile", DEFAULT_DOCKERFILE), c.get("context", DEFAULT_CONTEXT)))
        for comp, _, _ in rows:
            if comp and is_platform(app_name(repo, comp)):
                raise Refused(f"component {comp!r} would deploy to {app_name(repo, comp)!r}, a name the stack keeps for itself")
    for _, d, c in rows:
        check_path(d, "dockerfile", False, src)
        check_path(c, "context", True, src)
    return rows


def resolve(src, dockerfile, context):
    # Only an empty value means "not passed": what is passed, even the
    # default's own spelling, wins over the file.
    if not dockerfile or not context:
        cfg = load(src)
        dockerfile = dockerfile or cfg.get("dockerfile", DEFAULT_DOCKERFILE)
        context = context or cfg.get("context", DEFAULT_CONTEXT)
    return check_path(dockerfile, "dockerfile", False, src), check_path(context, "context", True, src)


def check_repo(repo):
    if not REPO.fullmatch(repo or ""):
        raise Refused(f"{repo!r} is not an org/repo name")
    return repo


LABEL = re.compile(r"^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")


def dns(part):
    """A DNS label from a Gitea name, one to one: Gitea names are case-insensitive, so
    lower-case is safe; '_' becomes '--u-' and '.' becomes '--d-'. A name that already
    holds '--' is refused, so no two Gitea names map to the same label (a_b, a.b and a-b
    stay three different labels), and a plain '-' can never be taken for an escape."""
    low = part.lower()
    if "--" in low:
        raise Refused(f"{part!r} holds '--'; Hatchyard cannot name an application or image for it without mixing it up with another repository")
    out = low.replace("_", "--u-").replace(".", "--d-")
    if not LABEL.fullmatch(out):
        raise Refused(f"{part!r} cannot be used in an application or image name (it must start and end with a letter or digit)")
    return out


def app_name(repo, component=""):
    """<org>-<repo>[-<component>] as a DNS label (at most 63 characters; longer
    names are cut and given a hash of the whole name, so the result is stable)."""
    org, name = check_repo(repo).split("/", 1)
    full = "-".join(p for p in (dns(org), dns(name), component) if p)
    if len(full) > 63:
        full = full[:54].rstrip("-") + "-" + hashlib.sha1(full.encode()).hexdigest()[:8]
    return full


def image_repository(repo, component=""):
    """<org>/<repo>, or <org>/<repo>--c-<component>: the marker holds '--', which no
    repository's mapped name does, so a component's image can never be the image of
    another repository, whether or not that repository exists yet."""
    org, name = check_repo(repo).split("/", 1)
    return f"{dns(org)}/{dns(name)}" + (f"--c-{component}" if component else "")


def is_platform(name):
    return name in PLATFORM or name.startswith(PLATFORM_PREFIX)


def check_app(path, repo, expected):
    """The application must be named for this repository, must say it was made
    for exactly this org/repo, and must not be one of the stack's own."""
    check_repo(repo)
    if is_platform(expected):
        raise Refused(f"{expected!r} is a name the stack keeps for itself")
    try:
        with open(path, encoding="utf-8") as f:
            app = json.load(f)
        meta, spec = app.get("metadata") or {}, app.get("spec") or {}
    except (OSError, ValueError, AttributeError):
        raise Refused("ArgoCD's answer about the application could not be read")
    if meta.get("name") != expected:
        raise Refused(f"ArgoCD answered for {meta.get('name')!r}, not {expected!r}")
    notes = meta.get("annotations") or {}
    said = notes.get(ANNOTATION, "")
    if said.lower() != repo.lower():
        raise Refused(f"application {expected} is not marked as {repo}'s ({ANNOTATION} is {said!r}); "
                      f"create it for this repository, named {expected}")
    ns = (spec.get("destination") or {}).get("namespace", "")
    if not NAME.fullmatch(ns) or is_platform(ns):
        raise Refused(f"application {expected} deploys into {ns!r}, which a build may not write to")
    return ns, notes.get(DEPLOYED, "")


def main(argv):
    try:
        if len(argv) == 3 and argv[0] == "plan":
            for row in plan(argv[1], argv[2]):
                print("\t".join(row))
        elif len(argv) == 4 and argv[0] == "resolve":
            print("\t".join(resolve(argv[1], argv[2], argv[3])))
        elif len(argv) in (2, 3) and argv[0] == "appname":
            print(app_name(argv[1], argv[2] if len(argv) == 3 else ""))
        elif len(argv) in (2, 3) and argv[0] == "image":
            print(image_repository(argv[1], argv[2] if len(argv) == 3 else ""))
        elif len(argv) == 4 and argv[0] == "check-app":
            print("\t".join(check_app(argv[1], argv[2], argv[3])))
        else:
            raise Refused("usage: pipeline.py plan|resolve|appname|image|check-app ...")
    except Refused as e:
        print(f"pipeline: {e}", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
