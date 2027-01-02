#!/usr/bin/env python3
"""The ClusterRole of the git-provider chart names its kinds.

No rule holds a wildcard, whatever is listed in fromRef.resources; a listed kind gets `get` and nothing else; an entry
that is not one namespaced kind, or that is a Secret, is refused. Two controls at the end show that the check notices a
wildcard and an extra right.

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
G = "git.krateo.io"
ALL = ["create", "delete", "get", "list", "patch", "update", "watch"]
# (group, resource): verbs, everything the program uses.
WANT = {
    (G, "localresources"): ALL, (G, "repoes"): ALL,
    (G, "localresources/status"): ["get", "patch", "update"], (G, "repoes/status"): ["get", "patch", "update"],
    ("", "secrets"): ["get", "list", "watch"], ("", "configmaps"): ["get", "list", "watch"],
    ("", "events"): ["create", "patch", "update"], ("events.k8s.io", "events"): ["create", "patch", "update"],
}
REFUSED = [
    {"apiGroup": "", "resource": "secrets"}, {"apiGroup": "example.com", "resource": "secrets"}, {"resource": "secret"},
    {"apiGroup": "apps", "resource": "*"}, {"apiGroup": "*", "resource": "deployments"}, {"apiGroup": "*", "resource": "*"},
    {"apiGroup": "apps", "resource": "deployments/scale"}, {"apiGroup": "apps", "resource": "Deployment"},
    {"apiGroup": "apps/v1", "resource": "deployments"}, {"apiGroup": "apps", "resource": ""}, {"apiGroup": "apps"},
    {"resource": "namespaces"}, {"resource": "nodes"}, {"resource": "persistentvolumes"},
    {"apiGroup": "rbac.authorization.k8s.io", "resource": "clusterroles"},
]


def stamp(path):
    p = os.path.join(path, "Chart.yaml")
    with open(p) as f:
        text = f.read().replace("CHART_VERSION", "0.0.0").replace("APP_VERSION", "0.0.0")
    with open(p, "w") as f:
        f.write(text)
    return path


def render(chart, resources):
    cmd = ["helm", "template", "t", chart, "--set-json", "fromRef.resources=" + json.dumps(resources)]
    return subprocess.run(cmd, capture_output=True, text=True)


def rights(chart, resources):
    r = render(chart, resources)
    if r.returncode:
        sys.exit("the chart does not render: " + r.stderr)
    roles = [d for d in yaml.safe_load_all(r.stdout) if d and d["kind"] in ("ClusterRole", "Role")]
    if len(roles) != 1:
        sys.exit("%d roles rendered, expected 1: the check is broken, not the chart clean" % len(roles))
    got = {}
    for rule in roles[0]["rules"]:
        if set(rule) != {"apiGroups", "resources", "verbs"}:
            sys.exit("a rule with other fields: %s" % rule)
        for g in rule["apiGroups"]:
            for k in rule["resources"]:
                got.setdefault((g, k), set()).update(rule["verbs"])
    return {k: sorted(v) for k, v in got.items()}


with tempfile.TemporaryDirectory() as tmp:
    chart = stamp(shutil.copytree(CHART, os.path.join(tmp, "chart")))
    bad = []
    if rights(chart, []) != WANT:
        bad.append("default rights: %s" % rights(chart, []))
    listed = [{"apiGroup": "apps", "resource": "deployments"}, {"resource": "services"}]
    if rights(chart, listed) != {**WANT, ("apps", "deployments"): ["get"], ("", "services"): ["get"]}:
        bad.append("rights with a list: %s" % rights(chart, listed))
    for entry in REFUSED:
        r = render(chart, [entry])
        if r.returncode == 0 or ("fromRef" not in r.stderr):
            bad.append("accepted, or refused for another reason: %s %s" % (entry, r.stderr))
    # Controls: a planted wildcard and a planted right are noticed.
    role = os.path.join(chart, "templates", "clusterrole.yaml")
    with open(role) as f:
        text = f.read()
    for planted in ('  - apiGroups: ["*"]\n    resources: ["*"]\n    verbs: ["get"]\n', '  - apiGroups: ["apps"]\n    resources: ["deployments"]\n    verbs: ["get"]\n'):
        with open(role, "w") as f:
            f.write(text.replace("rules:\n", "rules:\n" + planted, 1))
        if rights(chart, []) == WANT:
            bad.append("control: a planted rule is not noticed: " + planted)
    if bad:
        sys.exit("\n".join(bad))
    print("role: %d kinds, 2 listed kinds, %d entries refused, 2 controls noticed" % (len(WANT), len(REFUSED)))
