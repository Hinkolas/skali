"""Guest-side checks for the disposable v0.1.4 registry upgrade rehearsal."""

import base64
import hashlib
import io
import json
import os
import subprocess
import sys
import tarfile
import time
from datetime import datetime, timedelta
from pathlib import Path
from urllib.parse import urljoin
from urllib.request import Request, urlopen

OLD = "v0.1.4"
NEW = Path("/tmp/rehearsal/target-version").read_text().strip()
EMAIL = "admin@skali.e2e.test"
REPO = "cache/docker.io/library/alpine"
REG = f"http://127.0.0.1:30500/v2/{REPO}/"
MIME = "application/vnd.oci.image.manifest.v1+json"
CLAIM = "skali-registry-data"
STATE = ["-n", "skali-cluster-system", "configmap", "skali-cluster-state"]
SYSTEM = ["-n", "skali-system"]
JOURNAL = "registry-migration.json"
COORDINATOR = "skali-coordinator.service"


def run(*args, **kwargs):
    return subprocess.check_output(args, text=True, timeout=60, **kwargs).strip()


def kube(*args):
    return run("k3s", "kubectl", *args)


def document():
    data = json.loads(kube("get", *STATE, "-o", "json"))["data"]
    return json.loads(data["state.json"]), json.loads(data.get(JOURNAL, "{}"))


def login():
    ip = kube("get", *SYSTEM, "svc", "skalid", "-o", "jsonpath={.spec.clusterIP}")
    api = "http://" + ip
    credentials = {"email": EMAIL, "password": Path("password").read_text().strip()}
    req = Request(
        api + "/api/v1/auth/login",
        json.dumps(credentials).encode(),
        {"Content-Type": "application/json"},
    )
    with urlopen(req, timeout=15) as result:
        token = json.load(result)["session"]["token"]
        instance = result.headers["Skali-Instance"]
    assert token and instance
    return api, token, instance


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def registry():
    api, token, _ = login()
    basic = base64.b64encode(f"{EMAIL}:{token}".encode()).decode()
    url = f"{api}/token?service=skali-registry&scope=repository:{REPO}:push,pull"
    with urlopen(
        Request(url, headers={"Authorization": "Basic " + basic}), timeout=15
    ) as reply:
        bearer = json.load(reply)["token"]

    def request(method, path, body=None, mime="application/octet-stream"):
        headers = {
            "Authorization": "Bearer " + bearer,
            "Content-Type": mime,
            "Accept": MIME,
        }
        url = urljoin(REG, path)
        assert url.startswith(REG)
        with urlopen(Request(url, body, headers, method=method), timeout=120) as reply:
            return reply.headers.get("Location"), reply.read()

    return request


def seed():
    state, journal = document()
    assert (
        state["cluster"] == "e2e"
        and not journal
        and state["platform"]["version"] == OLD
    )
    pvc = json.loads(kube("get", *SYSTEM, "pvc", CLAIM, "-o", "json"))
    uid = pvc["metadata"]["uid"]
    volume = pvc["spec"]["volumeName"]
    path = f"/var/lib/rancher/k3s/storage/pvc-{uid}_skali-system_{CLAIM}"
    assert Path(path).is_dir() and volume == "pvc-" + uid
    request = registry()

    def upload(data, mime):
        location, _ = request("POST", "blobs/uploads/", b"")
        request("PUT", location + "&digest=" + digest(data), data)
        return {"mediaType": mime, "digest": digest(data), "size": len(data)}

    layers = []
    for index in range(10):
        stream = io.BytesIO()
        with tarfile.open(fileobj=stream, mode="w") as archive:
            item = tarfile.TarInfo(f"layer-{index}")
            item.size = 64 << 20
            archive.addfile(item, io.BytesIO(os.urandom(item.size)))
        layers.append(
            upload(stream.getvalue(), "application/vnd.oci.image.layer.v1.tar")
        )
    arch = {"aarch64": "arm64", "x86_64": "amd64"}[os.uname().machine]
    config = json.dumps(
        {
            "architecture": arch,
            "os": "linux",
            "rootfs": {"type": "layers", "diff_ids": [x["digest"] for x in layers]},
        }
    ).encode()
    descriptor = upload(config, "application/vnd.oci.image.config.v1+json")
    body = json.dumps(
        {"schemaVersion": 2, "mediaType": MIME, "config": descriptor, "layers": layers}
    ).encode()
    request("PUT", "manifests/rehearsal", body, MIME)
    Path("source.json").write_text(
        json.dumps(
            {"uid": uid, "volume": volume, "path": path, "manifest": digest(body)}
        )
    )
    verify()


def verify():
    source = json.loads(Path("source.json").read_text())
    request = registry()
    for ref in ("rehearsal", source["manifest"]):
        _, data = request("GET", "manifests/" + ref)
        assert digest(data) == source["manifest"]
    manifest = json.loads(data)
    for obj in [manifest["config"], *manifest["layers"]]:
        _, data = request("GET", "blobs/" + obj["digest"])
        assert len(data) == obj["size"] and digest(data) == obj["digest"]
    print(
        "Verified tag, manifest, config and all layers", source["manifest"], flush=True
    )


def upgrade():
    api, token, instance = login()
    os.environ["XDG_CONFIG_HOME"] = str(Path("config").resolve())
    os.environ["XDG_CACHE_HOME"] = str(Path("cache").resolve())
    cfg = Path("config/skali/config.yaml")
    cfg.parent.mkdir(parents=True, exist_ok=True)
    remote = {"master": api, "token": token, "instance": instance, "version": OLD}
    cfg.write_text(json.dumps({"current_remote": "e2e", "remotes": {"e2e": remote}}))
    for release, binary in [(OLD, "old/skali"), (NEW, "new/skali")]:
        directory = Path("cache/skali/cli", release)
        directory.mkdir(parents=True, exist_ok=True)
        data = Path(binary).read_bytes()
        (directory / "skali").write_bytes(data)
        (directory / "skali").chmod(0o700)
        (directory / "skali.sha256").write_text(hashlib.sha256(data).hexdigest())
    subprocess.run(
        [
            "new/skali",
            "cluster",
            "upgrade",
            "--remote",
            "e2e",
            "--version",
            NEW,
            "--yes",
            "--approve-registry-migration",
            "--wait",
        ],
        check=True,
        timeout=1800,
    )


def interrupt():
    # Upgrading k3s restarts the API server before the migration. Reconnect
    # the watch and read the current state again after each disconnect.
    deadline = time.monotonic() + 1800
    while time.monotonic() < deadline:
        if watch_migration():
            return
        time.sleep(1)
    raise RuntimeError("cluster watch timed out before commit")


def watch_migration():
    # Keep one watch open so even the short boundary between commit and
    # rollout is observable. Kill the service process and let systemd restart it.
    template = '{{index .data "state.json"}}|||{{index .data "registry-migration.json"}}{{"\\n"}}'
    command = [
        "k3s",
        "kubectl",
        "get",
        *STATE,
        "--watch",
        "-o",
        "go-template=" + template,
    ]
    with subprocess.Popen(command, stdout=subprocess.PIPE, text=True) as watcher:
        try:
            last = None
            for line in watcher.stdout:
                raw, _, migration = line.partition("|||")
                state = json.loads(raw)
                op = state.get("operations", {}).get(state.get("currentOperation"), {})
                if not op:
                    continue
                phase = (
                    json.loads(migration).get("Phase")
                    if migration.startswith("{")
                    else None
                )
                activity = op.get("activity", "")
                progress = op["phase"], phase, activity
                if progress != last:
                    print(*progress, flush=True)
                    last = progress
                if op.get("awaitingRegistryApproval"):
                    Path("approval").write_text(op["id"])
                if (
                    phase == "copying"
                    and "Verified " in activity
                    and not Path("copying").exists()
                ):
                    assert Path("approval").read_text() == op["id"]
                    run(
                        "systemctl",
                        "kill",
                        "--kill-whom=main",
                        "--signal=SIGKILL",
                        COORDINATOR,
                    )
                    Path("copying").write_text(migration)
                    print("Interrupted partial copy", flush=True)
                if phase == "committed" and not Path("committed").exists():
                    assert (
                        json.loads(Path("copying").read_text())["ID"]
                        == json.loads(migration)["ID"]
                    )
                    run(
                        "systemctl",
                        "kill",
                        "--kill-whom=main",
                        "--signal=SIGKILL",
                        COORDINATOR,
                    )
                    Path("committed").write_text(migration)
                    print("Interrupted after commit", flush=True)
                    return True
            return False
        finally:
            watcher.terminate()


def wait_for(predicate, seconds=180):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        state, migration = document()
        if predicate(migration):
            return state, migration
        time.sleep(2)
    raise RuntimeError(f"timed out waiting for registry cleanup: {migration}")


def cleanup_status(expected):
    api, token, _ = login()
    req = Request(
        api + "/v1/system/updates",
        headers={"Authorization": "Bearer " + token, "Skali-Client-Version": NEW},
    )
    with urlopen(req, timeout=15) as result:
        status = json.load(result)
    cleanup = status["registry_cleanup"]
    print("Software Update:", cleanup, flush=True)
    assert cleanup["state"] == expected
    assert status["operation"]["phase"] == "complete"
    assert status["installed"]["registry_backend"] == "s3"


def accelerate(field):
    # Advance only the test journal's clock, preserving every safety gate.
    data = json.loads(kube("get", *STATE, "-o", "json"))["data"]
    original = data[JOURNAL]
    j = json.loads(original)
    assert j["ID"] == json.loads(Path("committed").read_text())["ID"]
    assert field in ("RetireAfter", "NextCheck") and field in j
    j[field] = "2001-01-01T00:00:00Z"
    path = "/data/" + JOURNAL
    patch = [
        {"op": "test", "path": path, "value": original},
        {"op": "replace", "path": path, "value": json.dumps(j)},
    ]
    kube("patch", *STATE, "--type=json", "-p", json.dumps(patch))


def verify_replication(count):
    def master(path):
        return json.loads(
            kube(
                "exec",
                "-n",
                "skali-platform",
                "seaweed-master-0",
                "--",
                "wget",
                "-qO-",
                "http://127.0.0.1:9333/dir/" + path,
            )
        )

    layouts = master("status")["Topology"]["Layouts"]
    volumes = [
        vid
        for layout in layouts
        if layout["collection"] == "skali-registry"
        for vid in layout["writables"]
    ]
    assert volumes, layouts
    for vid in volumes:
        locations = master(f"lookup?volumeId={vid}")["locations"]
        assert len({loc["url"] for loc in locations}) == count, locations
    print(f"Verified {count} storage hosts per writable registry volume", flush=True)


def retained():
    state, migration = wait_for(lambda j: "RetireAfter" in j)
    source = json.loads(Path("source.json").read_text())
    assert state["cluster"] == "e2e" and state["platform"]["version"] == NEW
    assert state["platform"]["registryBackend"] == "s3"
    assert migration["ClaimUID"] == source["uid"]
    assert migration["VolumeName"] == source["volume"]
    assert migration["ID"] == json.loads(Path("committed").read_text())["ID"]
    assert migration["OperationID"] == Path("approval").read_text()
    op = state["operations"][migration["OperationID"]]
    assert op["phase"] == "complete" and not state.get("currentOperation")
    assert all(step["phase"] == "complete" for step in op["nodeSteps"].values())
    count = int(sys.argv[2])
    assert len(op["nodeSteps"]) == count
    for namespace, resource in [
        ("skali-system", "deployment/skali-registry"),
        ("skali-platform", "daemonset/seaweed-volume"),
    ]:
        status = json.loads(kube("get", "-n", namespace, resource, "-o", "json"))[
            "status"
        ]
        assert status.get("numberReady", status.get("readyReplicas")) == count, status
    verify_replication(count)
    assert datetime.fromisoformat(migration["RetireAfter"]) - datetime.fromisoformat(
        op["completedAt"]
    ) == timedelta(days=1)
    assert Path(source["path"]).is_dir()
    assert (
        kube("get", *SYSTEM, "pvc", CLAIM, "-o", "jsonpath={.metadata.uid}")
        == source["uid"]
    )
    cleanup_status("retained")
    verify()


def check_consumer(source):
    # A terminating or read-only consumer still owns a reference to the claim.
    pod = "registry-rehearsal-reader"
    image = kube(
        "get",
        *SYSTEM,
        "deploy/skali-registry",
        "-o",
        "jsonpath={.spec.template.spec.containers[0].image}",
    )
    reader = {
        "apiVersion": "v1",
        "kind": "Pod",
        "metadata": {"name": pod},
        "spec": {
            "automountServiceAccountToken": False,
            "terminationGracePeriodSeconds": 1,
            "containers": [
                {
                    "name": "reader",
                    "image": image,
                    "command": ["sleep", "300"],
                    "volumeMounts": [
                        {"name": "original", "mountPath": "/data", "readOnly": True}
                    ],
                }
            ],
            "volumes": [
                {
                    "name": "original",
                    "persistentVolumeClaim": {"claimName": CLAIM, "readOnly": True},
                }
            ],
        },
    }
    run("k3s", "kubectl", "create", *SYSTEM, "-f", "-", input=json.dumps(reader))
    try:
        kube("wait", *SYSTEM, "--for=condition=Ready", "pod/" + pod, "--timeout=45s")
        accelerate("NextCheck")
        wait_for(lambda j: "pod still references" in j.get("RetireError", ""))
        cleanup_status("blocked")
        assert (
            kube("get", *SYSTEM, "pvc", CLAIM, "-o", "jsonpath={.metadata.uid}")
            == source["uid"]
        )
    finally:
        kube("delete", *SYSTEM, "pod", pod, "--timeout=45s")


def cleanup():
    retained()
    source = json.loads(Path("source.json").read_text())

    # Remove the gateway endpoints without touching the filer or its data.
    def gateway(value):
        patch = {"spec": {"selector": {"rehearsal": value}}}
        kube(
            "patch",
            "service",
            "seaweed-s3",
            "-n",
            "skali-platform",
            "--type=merge",
            "-p",
            json.dumps(patch),
        )

    try:
        gateway("offline")
        accelerate("RetireAfter")
        wait_for(lambda j: "S3 verification failed" in j.get("RetireError", ""))
        cleanup_status("blocked")
        assert (
            kube("get", *SYSTEM, "pvc", CLAIM, "-o", "jsonpath={.metadata.uid}")
            == source["uid"]
        )
        assert Path(source["path"]).is_dir()
    finally:
        gateway(None)

    kube("rollout", "status", *SYSTEM, "deploy/skali-registry", "--timeout=45s")
    verify()
    check_consumer(source)
    accelerate("NextCheck")
    wait_for(lambda j: "DeleteStartedAt" in j)
    run("systemctl", "restart", COORDINATOR)
    _, final = wait_for(lambda j: j["Phase"] == "retired")
    assert final["DiskConfirmed"] and not Path(source["path"]).exists()
    assert not kube("get", *SYSTEM, "pvc", CLAIM, "--ignore-not-found", "-o", "name")
    assert not kube("get", "pv", source["volume"], "--ignore-not-found", "-o", "name")
    cleanup_status("retired")
    verify()


if __name__ == "__main__":
    os.umask(0o077)
    assert Path.cwd() == Path("/tmp/rehearsal")
    assert run("hostname") == "lima-skali-e2e"
    if not __debug__:
        raise RuntimeError("Run with Python assertions enabled")
    commands = {
        "cleanup": cleanup,
        "retained": retained,
        "interrupt": interrupt,
        "seed": seed,
        "upgrade": upgrade,
        "verify": verify,
    }
    commands[sys.argv[1]]()
