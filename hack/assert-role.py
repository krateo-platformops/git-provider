#!/usr/bin/env python3
"""What the git-provider chart lets its ServiceAccount do, in both modes of secretAccess.

Every role and every binding that the chart renders is read, and the complete rights are compared with what is expected:
nothing more, nothing less. No rule holds a wildcard. A kind in fromRef.resources gets `get` and nothing else. With
secretAccess.mode listed, Secrets are allowed by name, and all Secrets of a namespace only with allSecrets: a rule with
an empty resourceNames would allow all of them, so none is accepted. Entries that are not valid are refused, by the
schema and by the templates. Controls at the end show that the check notices rules and bindings that are not right.

Usage: assert-role.py <repo root>
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile

import yaml

CHART = os.path.join(sys.argv[1] if len(sys.argv) > 1 else ".", "helm", "git-provider")
NAME, HOME = "t-git-provider", "home"
ANY = None  # the rule holds for every name
G = "git.krateo.io"
ALL = ["create", "delete", "get", "list", "patch", "update", "watch"]

# Rights are written as {(group, resource, name): verbs}.
# What the program needs in every namespace, whatever the mode.
BASE = {
    (G, "localresources", ANY): ALL, (G, "repoes", ANY): ALL,
    (G, "localresources/status", ANY): ["get", "patch", "update"], (G, "repoes/status", ANY): ["get", "patch", "update"],
    ("", "events", ANY): ["create", "patch", "update"], ("events.k8s.io", "events", ANY): ["create", "patch", "update"],
}
MAPS = {("", "configmaps", ANY): ["get"]}
ALL_SECRETS = {("", "secrets", ANY): ["get"]}
KINDS = [{"apiGroup": "apps", "resource": "deployments"}, {"resource": "services"}]
KIND_RIGHTS = {("apps", "deployments", ANY): ["get"], ("", "services", ANY): ["get"]}


def secrets(*names):
    return {("", "secrets", n): ["get"] for n in names}


def chart_copy(tmp, name):
    """A copy with a version in it: helm refuses the placeholders."""
    path = shutil.copytree(CHART, os.path.join(tmp, name))
    meta = os.path.join(path, "Chart.yaml")
    with open(meta) as f:
        text = f.read().replace("CHART_VERSION", "0.0.0").replace("APP_VERSION", "0.0.0")
    with open(meta, "w") as f:
        f.write(text)
    return path


def render(chart, values, *flags):
    return subprocess.run(["helm", "template", "t", chart, "-n", HOME, "-f", "-", *flags],
                          input=json.dumps(values), capture_output=True, text=True)


def rights_of(role):
    got = {}
    for rule in role["rules"]:
        if not {"apiGroups", "resources", "verbs"} <= set(rule) <= {"apiGroups", "resources", "verbs", "resourceNames"}:
            raise AssertionError("a rule with other fields: %s" % rule)
        names = [ANY]
        if "resourceNames" in rule:
            names = rule["resourceNames"]
            # In Kubernetes, a resourceNames that is there and empty allows every name.
            if not names or not all(isinstance(n, str) and n for n in names):
                raise AssertionError("an empty resourceNames, or a name that is not a text: %s" % rule)
        for g in rule["apiGroups"]:
            for k in rule["resources"]:
                for n in names:
                    got.setdefault((g, k, n), set()).update(rule["verbs"])
    return {k: sorted(v) for k, v in got.items()}


def read(text):
    """(roles, bindings): {(kind, namespace, name): rights}, [(kind, namespace, role it names, subjects)]."""
    roles, bindings = {}, []
    for d in yaml.safe_load_all(text):
        if not d:
            continue
        where = d["metadata"].get("namespace")
        if d["kind"] in ("ClusterRole", "Role"):
            key = (d["kind"], where, d["metadata"]["name"])
            if key in roles or "aggregationRule" in d:
                raise AssertionError("rendered twice, or made from other roles: %s" % (key,))
            roles[key] = rights_of(d)
        elif d["kind"] in ("ClusterRoleBinding", "RoleBinding"):
            ref = d["roleRef"]
            subjects = [(s["kind"], s.get("namespace"), s["name"]) for s in d["subjects"]]
            bindings.append((d["kind"], where, (ref["kind"], ref["name"]), subjects))
    return roles, sorted(bindings, key=str)


def expected(cluster, namespaces=None, account=NAME):
    """The same shape as read, from the cluster-wide rights and {namespace: rights}."""
    who = [("ServiceAccount", HOME, account)]
    roles = {("ClusterRole", None, NAME): cluster}
    bindings = [("ClusterRoleBinding", None, ("ClusterRole", NAME), who)]
    for ns, rights in (namespaces or {}).items():
        roles[("Role", ns, NAME)] = rights
        bindings.append(("RoleBinding", ns, ("Role", NAME), who))
    return roles, sorted(bindings, key=str)


def problem(chart, values, want):
    """None when the chart renders exactly the rights in want."""
    for flags in ([], ["--skip-schema-validation"]):
        r = render(chart, values, *flags)
        if r.returncode:
            return "does not render: " + r.stderr.strip()
        try:
            got = read(r.stdout)
        except AssertionError as e:
            return str(e)
        if got != want:
            return "rights:\n  got      %s\n  expected %s" % (got, want)
    return None


def access(mode, *namespaces, kinds=(), **more):
    return {"secretAccess": {"mode": mode, "namespaces": list(namespaces)}, "fromRef": {"resources": list(kinds)}, **more}


NAMED = {"name": "a", "secrets": ["one", "two"]}
WIDE = {**BASE, **MAPS, **ALL_SECRETS}
# what: (values, expected)
CASES = {
    "default": ({}, expected(WIDE)),
    "no secretAccess at all": ({"secretAccess": None}, expected(WIDE)),
    "cluster with kinds": (access("cluster", kinds=KINDS), expected({**WIDE, **KIND_RIGHTS})),
    "cluster: the list has no effect": (access("cluster", NAMED, {"name": "b", "allSecrets": True}), expected(WIDE)),
    "listed, nothing in the list": (access("listed"), expected(BASE)),
    "names": (access("listed", NAMED), expected(BASE, {"a": {**MAPS, **secrets("one", "two")}})),
    "allSecrets": (access("listed", {"name": "a", "allSecrets": True}), expected(BASE, {"a": {**MAPS, **ALL_SECRETS}})),
    "neither": (access("listed", {"name": "a"}), expected(BASE, {"a": MAPS})),
    "emptied list": (access("listed", {"name": "a", "secrets": []}), expected(BASE, {"a": MAPS})),
    "emptied list, allSecrets false": (access("listed", {"name": "a", "secrets": [], "allSecrets": False}), expected(BASE, {"a": MAPS})),
    "names, allSecrets false": (access("listed", {"name": "a", "secrets": ["one"], "allSecrets": False}),
                                expected(BASE, {"a": {**MAPS, **secrets("one")}})),
    "the emptied list, with kinds": (access("listed", {"name": "a", "secrets": []}, kinds=KINDS), expected(BASE, {"a": {**MAPS, **KIND_RIGHTS}})),
    "everything, with kinds": (
        access("listed", NAMED, {"name": "b", "allSecrets": True}, {"name": "c"}, kinds=KINDS),
        expected(BASE,
                 {"a": {**MAPS, **secrets("one", "two"), **KIND_RIGHTS}, "b": {**MAPS, **ALL_SECRETS, **KIND_RIGHTS}, "c": {**MAPS, **KIND_RIGHTS}})),
    "names that look like numbers and booleans": (access("listed", {"name": "123", "secrets": ["123", "true", "1e3", "a.b"]}),
                                                  expected(BASE, {"123": {**MAPS, **secrets("123", "true", "1e3", "a.b")}})),
    "another ServiceAccount": (access("listed", NAMED, serviceAccount={"create": False, "name": "mine"}),
                               expected(BASE, {"a": {**MAPS, **secrets("one", "two")}}, account="mine")),
}

KIND_REFUSED = [
    {"apiGroup": "", "resource": "secrets"}, {"apiGroup": "example.com", "resource": "secrets"}, {"resource": "secret"},
    {"apiGroup": "apps", "resource": "*"}, {"apiGroup": "*", "resource": "deployments"}, {"apiGroup": "*", "resource": "*"},
    {"apiGroup": "apps", "resource": "deployments/scale"}, {"apiGroup": "apps", "resource": "Deployment"},
    {"apiGroup": "apps/v1", "resource": "deployments"}, {"apiGroup": "apps", "resource": ""}, {"apiGroup": "apps"},
    {"resource": "namespaces"}, {"resource": "nodes"}, {"resource": "persistentvolumes"},
    {"apiGroup": "rbac.authorization.k8s.io", "resource": "clusterroles"},
]
BAD_SECRETS = ["", "*", "a*", "Upper", "a_b", "-a", "a-", "a..b", "a/b", "a b", "a\n", "a" * 254, None, 123, True, ["a"], {"name": "a"}]
BAD_NAMESPACES = ["", "*", "Upper", "a.b", "a_b", "-a", "a-", "a b", "a\n", "a" * 64, None, 123, True]
# Refused by the schema, and by the templates when the schema is skipped.
REFUSED = [access("listed", {"name": "a", "secrets": [s]}) for s in BAD_SECRETS]
REFUSED += [access("listed", {"name": n, "secrets": ["one"]}) for n in BAD_NAMESPACES]
REFUSED += [access("listed", {"secrets": ["one"]}), access("listed", "a")]
REFUSED += [access("listed", {"name": "a", "secrets": "one"}), access("listed", {"name": "a", "secrets": {"one": "x"}})]
REFUSED += [access("listed", {"name": "a", "allSecrets": v}) for v in ("true", "false", 1, [])]
REFUSED += [access(m) for m in ("", "Listed", "all", "*", True)]
REFUSED += [{"secretAccess": {"mode": "listed", "namespaces": {"a": {"name": "a"}}}}, {"secretAccess": "listed"}]
# Refused by the templates, with a sentence that holds these words. In both modes: a list is checked before the switch.
SENTENCES = [
    ([{"name": "a", "secrets": ["one"], "allSecrets": True}], ['namespace "a"', "Keep one of them"]),
    ([NAMED, {"name": "b"}, {"name": "a", "allSecrets": True}], ['the namespace "a" is listed twice']),
    ([NAMED, NAMED], ['the namespace "a" is listed twice']),
]

# These are rendered with every control.
CONTROL_CASES = ["default", "emptied list", "everything, with kinds"]
# A change to a template that gives other rights: (file, text to replace, replacement).
ROLE, ACCESS, HELPERS = "clusterrole.yaml", "secretaccess.yaml", "_helpers.tpl"
RULE = '  - apiGroups: ["%s"]\n    resources: ["%s"]\n    verbs: ["get"]\n'
CONTROLS = {
    "a wildcard": (ROLE, "rules:\n", "rules:\n" + RULE % ("*", "*")),
    "another kind": (ROLE, "rules:\n", "rules:\n" + RULE % ("apps", "deployments")),
    "every Secret in the cluster-wide role": (ROLE, "rules:\n", "rules:\n" + RULE % ("", "secrets")),
    "every Secret in the roles of the namespaces": (ACCESS, "rules:\n", "rules:\n" + RULE % ("", "secrets")),
    "the wide rules in both modes": (ROLE, '{{- if eq $mode "cluster" }}', "{{- if true }}"),
    "an empty resourceNames": (HELPERS, "{{- else if .secrets }}", "{{- else }}"),
    "a missing resourceNames": (HELPERS, "  resourceNames:\n    {{- range .secrets }}\n    - {{ . | quote }}\n    {{- end }}\n", ""),
    "a missing binding": (ACCESS, "kind: RoleBinding\n", "kind: ConfigMap\n"),
    "a binding to another account": (ACCESS, '{{ include "git-provider.serviceAccountName" $root | quote }}', '"default"'),
    "a binding in the whole cluster": (ACCESS, "kind: RoleBinding\n", "kind: ClusterRoleBinding\n"),
}

with tempfile.TemporaryDirectory() as tmp:
    chart = chart_copy(tmp, "chart")
    bad = []
    for what, (values, want) in CASES.items():
        why = problem(chart, values, want)
        if why:
            bad.append("%s: %s" % (what, why))

    for entry in KIND_REFUSED:
        for mode in ("cluster", "listed"):
            r = render(chart, access(mode, kinds=[entry]))
            if r.returncode == 0 or "fromRef" not in r.stderr:
                bad.append("fromRef.resources, mode %s: accepted, or refused for another reason: %s %s" % (mode, entry, r.stderr))
    for values in REFUSED:
        # The schema and the templates name the place in different ways; the template's sentence begins with its own text.
        for flags, word in (([], "values don't meet the specifications of the schema"), (["--skip-schema-validation"], ": secretAccess")):
            r = render(chart, values, *flags)
            if r.returncode == 0 or word not in r.stderr:
                bad.append("accepted, or refused for another reason %s: %s %s" % (flags, values, r.stderr))
    for namespaces, words in SENTENCES:
        for mode in ("cluster", "listed"):
            r = render(chart, access(mode, *namespaces))
            if r.returncode == 0 or not all(w in r.stderr for w in words):
                bad.append("accepted, or without a clear sentence: %s %s" % (namespaces, r.stderr))

    noticed = 0
    for i, (what, (file, old, new)) in enumerate(CONTROLS.items()):
        planted = chart_copy(tmp, "control-%d" % i)
        path = os.path.join(planted, "templates", file)
        with open(path) as f:
            text = f.read()
        if old not in text:
            bad.append("control, %s: the text to replace is not in %s" % (what, file))
            continue
        with open(path, "w") as f:
            f.write(text.replace(old, new))
        # It counts only when the chart still renders: an error would be noticed for another reason.
        whys = [problem(planted, *case) for case in map(CASES.get, CONTROL_CASES)]
        if any(w and w.startswith("does not render") for w in whys) or not any(whys):
            bad.append("control, %s: not noticed, or the chart does not render" % what)
        noticed += any(whys)

    if bad:
        sys.exit("\n".join(bad))
    print("role: %d cases with their complete rights, %d kinds, %d values and %d lists refused, %d controls noticed"
          % (len(CASES), len(KIND_REFUSED), len(REFUSED), len(SENTENCES), noticed))
