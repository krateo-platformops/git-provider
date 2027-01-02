#!/usr/bin/env python3
"""Text values of the git-provider chart are checked and quoted.

Every string value must come back from the rendered YAML exactly as it was given, as text, also when it looks like a
number, a boolean or a comment (rendered without the schema, so that this tests the templates and not the patterns). A
value that is a name has a `pattern` or an `enum` in values.schema.json that refuses such a text. A string value that
is new in the schema fails here until it is listed in FIELDS.

Usage: assert-text-fields.py <repo root>
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile

import yaml

root = sys.argv[1] if len(sys.argv) > 1 else "."
CHART = os.path.join("helm", "git-provider")
# Each text would be read as something else, or cut short, if it were written without quotes.
TEXTS = ["123", "true", "a # b", "a: b"]


def one(docs, kind):
    found = [d for d in docs if d["kind"] == kind]
    if len(found) != 1:
        sys.exit("%d %s objects rendered: the check is broken, not the chart clean" % (len(found), kind))
    return found[0]


def names(docs):
    """Every place that carries the full name."""
    dep, crb, rb = one(docs, "Deployment"), one(docs, "ClusterRoleBinding"), one(docs, "RoleBinding")
    out = [d["metadata"]["name"] for d in docs]
    out += [crb["roleRef"]["name"], crb["subjects"][0]["name"], pod(docs)["serviceAccountName"]]
    out += [rb["roleRef"]["name"], rb["subjects"][0]["name"]]
    out += [container(docs)["envFrom"][0]["configMapRef"]["name"], one(docs, "HorizontalPodAutoscaler")["spec"]["scaleTargetRef"]["name"]]
    return out + [dep["metadata"]["name"]]


def pod(docs):
    return one(docs, "Deployment")["spec"]["template"]["spec"]


def container(docs):
    return pod(docs)["containers"][0]


def labels(docs):
    dep = one(docs, "Deployment")["spec"]
    maps = [d["metadata"]["labels"] for d in docs] + [dep["selector"]["matchLabels"], dep["template"]["metadata"]["labels"]]
    return [m["app.kubernetes.io/name"] for m in maps]


def env(name):
    return lambda docs: [one(docs, "ConfigMap")["data"][name]]


ENV = ["GIT_PROVIDER_DEBUG", "GIT_PROVIDER_POLL_INTERVAL", "GIT_PROVIDER_RATE_LIMIT_GOVERNOR", "GIT_PROVIDER_SERVICE_PORT_HACK", "HOME"]
# value -> (how to read it back, whether it is a name that the schema checks)
FIELDS = {
    "nameOverride": (labels, True),
    "fullnameOverride": (names, True),
    # the pod, the account that is created and the one that gets the role
    "serviceAccount.name": (lambda d: [pod(d)["serviceAccountName"], one(d, "ServiceAccount")["metadata"]["name"],
                                       one(d, "ClusterRoleBinding")["subjects"][0]["name"],
                                       one(d, "RoleBinding")["subjects"][0]["name"]], True),
    "image.repository": (lambda d: [container(d)["image"].rsplit(":", 1)[0]], True),
    "image.tag": (lambda d: [container(d)["image"].split(":", 1)[1]], True),
    "image.pullPolicy": (lambda d: [container(d)["imagePullPolicy"]], True),
}
FIELDS.update({"env." + e: (env(e), False) for e in ENV})
# Values that choose something and are written nowhere: the schema and the template refuse any other text.
CHOICES = {"secretAccess.mode"}


# every kind of object that the chart can render, once
EVERYTHING = {"autoscaling": {"enabled": True}, "secretAccess": {"mode": "listed", "namespaces": [{"name": "listed"}]}}


def strings(schema, prefix=""):
    for key, value in schema.get("properties", {}).items():
        if value.get("type") == "string":
            yield prefix + key
        yield from strings(value, prefix + key + ".")


def values(path, text):
    out = text
    for key in reversed(path.split(".")):
        out = {key: out}
    return {**EVERYTHING, **out}


# helm refuses the CHART_VERSION placeholder, so a copy with a version in it is rendered.
work = tempfile.TemporaryDirectory()
copy = os.path.join(work.name, "git-provider")
shutil.copytree(os.path.join(root, CHART), copy)
meta = os.path.join(copy, "Chart.yaml")
with open(meta) as f:
    stamped = f.read().replace("CHART_VERSION", "0.0.0").replace("APP_VERSION", "0.0.0")
with open(meta, "w") as f:
    f.write(stamped)


def helm(vals, *flags, release="r", namespace="ns"):
    with tempfile.NamedTemporaryFile("w", suffix=".json") as f:
        json.dump(vals, f)
        f.flush()
        return subprocess.run(["helm", "template", release, copy, "-n", namespace, "-f", f.name, *flags], capture_output=True, text=True)


with open(os.path.join(copy, "values.schema.json")) as f:
    listed = set(strings(json.load(f)))
if listed != set(FIELDS) | CHOICES:
    sys.exit("string values that differ between the schema and this check: %s" % sorted(listed ^ (set(FIELDS) | CHOICES)))
plain = helm({})
if plain.returncode:
    sys.exit("the chart does not render with its defaults: %s" % plain.stderr)

errors, checked = [], 0
for path, (read, is_name) in FIELDS.items():
    if is_name:
        r = helm(values(path, "not a name"))
        if r.returncode == 0 or path.split(".")[-1] not in r.stderr:
            errors.append("the schema accepts %s='not a name'" % path)
    # the key of an environment variable is a text too
    cases = [(values(path, t), read, t) for t in TEXTS]
    if path == "env.HOME":
        cases += [({**EVERYTHING, "env": {t: "v"}}, lambda d, t=t: [k for k in one(d, "ConfigMap")["data"] if k == t] or [None], t) for t in TEXTS]
    for vals, back, text in cases:
        r = helm(vals, "--skip-schema-validation")
        if r.returncode:
            errors.append("%s=%r does not render: %s" % (path, text, r.stderr.strip().splitlines()[0]))
            continue
        docs = [d for d in yaml.safe_load_all(r.stdout) if d]
        got = back(docs)
        wrong = [g for g in got if g != text]
        if wrong:
            errors.append("%s=%r comes back as %r in %d of %d places" % (path, text, wrong[0], len(wrong), len(got)))
        checked += len(got)

for path in sorted(CHOICES):
    for flags in ([], ["--skip-schema-validation"]):
        for t in TEXTS + [""]:
            r = helm(values(path, t), *flags)
            if r.returncode == 0 or path.split(".")[-1] not in r.stderr:
                errors.append("%s=%r is accepted %s" % (path, t, " ".join(flags)))

# the names of the release and its namespace are texts too
r = helm(EVERYTHING, release="123", namespace="456")
if r.returncode:
    errors.append("release 123 in namespace 456 does not render: %s" % r.stderr.strip().splitlines()[0])
else:
    docs = [d for d in yaml.safe_load_all(r.stdout) if d]
    got = [d["metadata"]["labels"]["app.kubernetes.io/instance"] for d in docs]
    if set(got) != {"123"}:
        errors.append("release 123: the instance label comes back as %r" % got[0])
    spaces = [one(docs, kind)["subjects"][0]["namespace"] for kind in ("ClusterRoleBinding", "RoleBinding")]
    if spaces != ["456", "456"]:
        errors.append("namespace 456 comes back as %r" % spaces)
    checked += len(got) + len(spaces)

# create false: refused without a name, by the schema and by the template; with a name, the pod and the role use it
for flags in ([], ["--skip-schema-validation"]):
    for name in ({}, {"name": ""}):
        r = helm({"serviceAccount": {"create": False, **name}}, *flags)
        if r.returncode == 0 or "serviceAccount" not in r.stderr:
            errors.append("serviceAccount.create false without a name is accepted %s" % " ".join(flags))
r = helm({"serviceAccount": {"create": False, "name": "mine"}})
if r.returncode:
    errors.append("serviceAccount.create false with a name does not render: %s" % r.stderr.strip().splitlines()[0])
else:
    docs = [d for d in yaml.safe_load_all(r.stdout) if d]
    got = [pod(docs)["serviceAccountName"], one(docs, "ClusterRoleBinding")["subjects"][0]["name"]]
    if got != ["mine", "mine"] or any(d["kind"] == "ServiceAccount" for d in docs):
        errors.append("serviceAccount.create false with the name mine: pod and role use %s" % got)
    checked += len(got)

if errors:
    print("\n".join(errors))
    sys.exit(1)
print("ok: %d values read back unchanged, %d string values listed" % (checked, len(listed)))
