"""Preview or apply a versioned AgentTeams Helm upgrade. See docs/usage/deployment/kubernetes.md."""

import argparse
import json
import re
import subprocess
import sys
import tarfile
import tempfile
import time
from pathlib import Path

import yaml


CONTROLLER = "agentteams.io/controller"
RUNTIME = "agentteams.io/runtime"


def run(*args, stdin=None):
    return subprocess.run(args, input=stdin, text=True, stdout=subprocess.PIPE, check=True).stdout


def container(spec, name):
    return next(c for c in spec["containers"] if c["name"] == name)


def defaults(deployment):
    controller = container(deployment["spec"]["template"]["spec"], "controller")
    env = {e["name"]: e.get("value") for e in controller["env"]}
    if env.get("AGENTTEAMS_WORKER_BACKEND") != "k8s":
        raise ValueError("Expected the Kubernetes worker backend")
    manager = json.loads(env["AGENTTEAMS_MANAGER_SPEC"])
    return {
        "controller": controller["image"],
        "manager": manager["image"] if env["AGENTTEAMS_MANAGER_ENABLED"] == "true" else None,
        "runtime": manager["runtime"],
        "default": env["AGENTTEAMS_DEFAULT_WORKER_RUNTIME"],
        "images": {key: value for key, value in env.items() if key.endswith("_WORKER_IMAGE")},
    }


def worker_image(config, runtime):
    prefix = "" if runtime == "openclaw" else runtime.upper().replace("-", "_") + "_"
    return config["images"].get(f"AGENTTEAMS_{prefix}WORKER_IMAGE")


def target_image(agent, old, new):
    spec = agent["spec"]
    name = agent["metadata"]["name"]
    runtime = spec.get("runtime")
    if agent["kind"] == "Manager":
        # The initializer persists the chart image in default.spec.image once.
        if (name == "default" and spec.get("image") and runtime == old["runtime"] == new["runtime"]
                and old["manager"] and spec.get("image") in (old["manager"], new["manager"])):
            return new["manager"]
        return None
    if (spec.get("image") or spec.get("deployMode", "Local") != "Local"
            or not spec.get("containerManaged", True) or spec.get("backendRuntime", "pod") != "pod"
            or spec.get("state", "Running") != "Running"):
        return None
    if not runtime and old["default"] != new["default"]:
        raise ValueError(f"{name}: pin the Worker runtime before changing the cluster default")
    runtime = runtime or new["default"]
    image = worker_image(new, runtime)
    if not image:
        raise ValueError(f"{name}: no target image for {runtime}")
    return image


def idle(agent):
    status = agent.get("status", {})
    if status.get("agentStatus") == "running" or status.get("runningTaskCount", 0) > 0:
        raise ValueError(f'{agent["metadata"]["name"]}: drain active tasks first')


def ready(pod, image):
    return (not pod["metadata"].get("deletionTimestamp")
            and container(pod["spec"], "worker")["image"] == image
            and any(c["type"] == "Ready" and c["status"] == "True"
                    for c in pod.get("status", {}).get("conditions", [])))


def owned(pod, agent, controller):
    meta = pod["metadata"]
    return (meta.get("labels", {}).get(CONTROLLER) == controller
            and any(ref.get("controller") and ref["uid"] == agent["metadata"]["uid"]
                    for ref in meta.get("ownerReferences", [])))


def rollout(kube, namespace, controller, agent, image, timeout, default_runtime):
    kind = agent["kind"].lower()
    name = agent["metadata"]["name"]
    resource = f"{kind}s.agentteams.io/{name}"
    live = json.loads(kube("get", resource, "-o", "json"))
    for key in ("uid", "generation"):
        if live["metadata"][key] != agent["metadata"][key]:
            raise ValueError(f"{resource} changed during upgrade")
    meta = live["metadata"]
    if meta.get("deletionTimestamp") or meta.get("labels", {}).get(CONTROLLER) != controller:
        raise ValueError(f"{resource} no longer managed by {controller}")
    idle(live)
    selector = f"{CONTROLLER}={controller},agentteams.io/{kind}={name}"

    def current():
        pods = json.loads(kube("get", "pods", "-l", selector, "-o", "json"))["items"]
        matches = [p for p in pods if owned(p, live, controller)]
        if len(matches) > 1:
            raise ValueError(f"Multiple Pods for {resource}")
        return matches[0] if matches else None

    if kind == "manager" and live["spec"].get("image") != image:
        # Optimistic patch: never overwrite an intervening runtime/image edit.
        patch = {"metadata": {"resourceVersion": meta["resourceVersion"]}, "spec": {"image": image}}
        kube("patch", resource, "--type=merge", "-p", json.dumps(patch))
    if live["spec"].get("state", "Running") != "Running":
        return

    pod = current()
    if kind == "worker" and pod and not pod["metadata"].get("deletionTimestamp"):
        runtime = pod["metadata"]["labels"].get(RUNTIME)
        if runtime != (live["spec"].get("runtime") or default_runtime):
            raise ValueError(f"{resource}: runtime change in progress")
        if container(pod["spec"], "worker")["image"] != image:
            # Keep spec.image unset for future releases. Respect PDBs and never
            # evict a replacement that happened to reuse the old Pod name.
            pod_name = pod["metadata"]["name"]
            eviction = {"apiVersion": "policy/v1", "kind": "Eviction",
                        "metadata": {"name": pod_name, "namespace": namespace},
                        "deleteOptions": {"preconditions": {"uid": pod["metadata"]["uid"]}}}
            kube("create", "--raw", f"/api/v1/namespaces/{namespace}/pods/{pod_name}/eviction",
                 "-f", "-", stdin=json.dumps(eviction))

    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        pod = current()
        if pod and ready(pod, image):
            print(f"Ready {resource} {image}")
            return
        time.sleep(3)
    raise ValueError(f"Timeout waiting for {resource} with image {image}")


def crds(chart):
    # Helm 3.14 "show crds" concatenates files without document separators.
    # Parse the parent chart's files individually, excluding nested subcharts.
    selected = []
    with tarfile.open(chart, "r:gz") as package:
        for member in package:
            if member.isfile() and re.fullmatch(r"agentteams/crds/[^/]+\.ya?ml", member.name):
                with package.extractfile(member) as stream:
                    for doc in yaml.safe_load_all(stream):
                        if (doc and doc.get("kind") == "CustomResourceDefinition"
                                and doc["spec"]["group"] == "agentteams.io"):
                            selected.append(doc)
    names = {doc["metadata"]["name"] for doc in selected}
    if not {"workers.agentteams.io", "managers.agentteams.io", "teams.agentteams.io"} <= names:
        raise ValueError("Incomplete AgentTeams CRDs")
    return yaml.safe_dump_all(selected), sorted(names)


def upgrade(args, work):
    context = run("kubectl", "config", "current-context").strip()
    ns, release = args.namespace, args.release
    print(f"Context {context}, namespace {ns}, release {release}, target {args.version}")

    def kube(*cmd, stdin=None):
        return run("kubectl", "--context", context, "-n", ns, *cmd, stdin=stdin)

    def helm(*cmd):
        return run("helm", "--kube-context", context, "-n", ns, *cmd)

    chart = work / f"agentteams-{args.version}.tgz"
    helm("pull", "agentteams", "--repo", "https://agentteams.cloud/helm-charts", "--version", args.version, "--destination", work)
    values = work / "values.json"
    values.write_text(json.dumps(json.loads(helm("get", "values", release, "-o", "json")) or {}))
    flags = ["-f", values]
    if args.values:
        overrides = work / "overrides.yaml"
        overrides.write_bytes(Path(args.values).read_bytes())
        flags.extend(["-f", overrides])
    rendered = yaml.safe_load(helm("template", release, chart, "--is-upgrade", *flags,
                                   "--show-only", "templates/controller/deployment.yaml"))
    controller = rendered["metadata"]["name"]
    if rendered["metadata"]["namespace"] != ns:
        raise ValueError("Use the release namespace for all components")
    deployment = "deployment/" + controller
    before = json.loads(kube("get", deployment, "-o", "json"))
    meta = before["metadata"]
    if (meta["annotations"]["meta.helm.sh/release-name"] != release
            or meta["annotations"]["meta.helm.sh/release-namespace"] != ns):
        raise ValueError("Controller belongs to another release")
    installed = meta["labels"]["app.kubernetes.io/version"]
    if tuple(map(int, installed.lstrip("v").split("."))) > tuple(map(int, args.version.split("."))):
        raise ValueError("Refusing to downgrade cluster-wide CRDs")
    old, new = defaults(before), defaults(rendered)
    if args.previous:
        saved = json.loads((args.previous / "source.json").read_text())
        if saved["uid"] != meta["uid"] or saved["target"] != args.version:
            raise ValueError("Backup is for another Controller or target")
        old = saved["defaults"]
    print(f'Controller {defaults(before)["controller"]} -> {new["controller"]}')
    manifest, names = crds(chart)
    print("Cluster-wide CRDs:", ", ".join(names))
    agents = json.loads(kube("get", "managers.agentteams.io,workers.agentteams.io",
                             "-l", f"{CONTROLLER}={controller}", "-o", "json"))["items"]
    plan = []
    for agent in agents:
        if agent["metadata"].get("labels", {}).get(CONTROLLER) != controller:
            raise ValueError("Unexpected agent outside the Controller scope")
        idle(agent)
        image = target_image(agent, old, new)
        print(f'{agent["kind"]}/{agent["metadata"]["name"]}: {image or "skip (custom or unmanaged)"}')
        if image:
            plan.append((agent, image))
    if not args.apply:
        print("Preview only. Back up data and drain tasks before passing --apply.")
        return

    backup = Path(tempfile.mkdtemp(prefix="agentteams-backup-", dir=Path.home()))
    print(f"Private configuration backup (contains secrets): {backup}", flush=True)
    (backup / "source.json").write_text(json.dumps({
        "uid": meta["uid"], "target": args.version, "defaults": old,
    }))
    (backup / "values.json").write_bytes(values.read_bytes())
    if args.values:
        (backup / "overrides.yaml").write_bytes(overrides.read_bytes())
    (backup / "agents.json").write_text(json.dumps(agents))
    (backup / "crds.json").write_text(kube("get", "crd", *names, "--ignore-not-found", "-o", "json"))
    apply = ["apply", "--server-side", "--field-manager=agentteams-upgrade", "-f", "-"]
    kube(*apply, "--dry-run=server", stdin=manifest)
    kube(*apply, stdin=manifest)
    kube("wait", "--for=condition=Established", "--timeout=90s", *["crd/" + n for n in names])
    helm("upgrade", release, chart, "--reset-values", *flags, "--wait", "--timeout", "15m")
    kube("rollout", "status", deployment, "--timeout=5m")
    after = json.loads(kube("get", deployment, "-o", "json"))
    if after["metadata"]["uid"] != meta["uid"] or defaults(after) != new:
        raise ValueError("Live Controller differs from upgrade plan")
    for agent, image in plan:
        rollout(kube, ns, controller, agent, image, args.timeout, new["default"])
    print("Upgrade complete. Verify a Matrix message and task before resuming traffic.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", required=True, help="Exact chart version without v")
    parser.add_argument("-n", "--namespace", default="agentteams-system")
    parser.add_argument("--release", default="agentteams")
    parser.add_argument("-f", "--values", help="Override saved user values")
    parser.add_argument("--previous", type=Path, help="Original backup for retrying a partial upgrade")
    parser.add_argument("--timeout", type=int, default=300, help="Seconds per agent")
    parser.add_argument("--apply", action="store_true", help="Write changes after draining tasks")
    args = parser.parse_args()
    if not re.fullmatch(r"\d+\.\d+\.\d+", args.version) or args.timeout <= 0:
        parser.error("Expected an exact chart version and positive timeout")
    with tempfile.TemporaryDirectory() as tmp:
        upgrade(args, Path(tmp))


if __name__ == "__main__":
    try:
        main()
    except yaml.YAMLError:
        sys.exit("Upgrade stopped: invalid chart YAML")
    except (OSError, ValueError, KeyError, StopIteration, tarfile.TarError, subprocess.CalledProcessError) as error:
        sys.exit(f"Upgrade stopped: {error}")
