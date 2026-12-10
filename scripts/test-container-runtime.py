"""Exercise the packaged Status service with disposable Docker volumes."""

import json
import subprocess
import sys
import time


image = sys.argv[1]
service_user = "10001:10001"
containers = []
volumes = []


def docker(*args, check=True):
    return subprocess.run(
        ["docker", *args], check=check, capture_output=True, text=True, timeout=25
    )


def volume():
    name = docker("volume", "create").stdout.strip()
    volumes.append(name)
    return name


def mount(name, target="/data", read_only=False):
    option = f"type=volume,source={name},target={target}"
    return option + (",readonly" if read_only else "")


def start(data, user=None):
    args = [
        "run", "-d", "--network", "none", "--read-only", "--cap-drop", "ALL",
        "--security-opt", "no-new-privileges", "--mount", mount(data),
        "-e", "STATUS_ORIGIN=http://127.0.0.1:1",
    ]
    if user is not None:
        args.extend(["--user", user])
    container = docker(*args, image, "-every=1h", "-retry=0").stdout.strip()
    containers.append(container)
    return container


def stop(container):
    docker("stop", "--time", "8", container)
    docker("rm", container)
    containers.remove(container)


def identity(container, user):
    uid, gid = user.split(":")
    output = docker("exec", container, "cat", "/proc/1/status").stdout
    fields = {
        line.split(":")[0]: line.split()[1:]
        for line in output.splitlines()
        if line.startswith(("Uid:", "Gid:"))
    }
    assert fields == {"Uid": [uid] * 4, "Gid": [gid] * 4}, fields
    owner = docker("exec", container, "stat", "-c", "%u:%g", "/data/status.db").stdout.strip()
    assert owner == user, owner


def history(container, previous=None):
    for _ in range(30):
        result = docker(
            "exec", container, "wget", "-qO-", "http://127.0.0.1:8090/api/summary",
            check=False,
        )
        if result.returncode == 0:
            assert len(result.stdout) <= 1024 * 1024
            summary = json.loads(result.stdout)
            checks = {
                row["id"]: (sum(day["checks"] for day in row["days"]), row["checkedAt"])
                for row in summary["components"]
            }
            assert summary["alerts"] is False
            if checks and all(count > 0 for count, _ in checks.values()):
                if previous is None:
                    return checks
                if checks.keys() == previous.keys() and all(
                    count > previous[key][0] and timestamp > previous[key][1]
                    for key, (count, timestamp) in checks.items()
                ):
                    return checks
        elif docker("inspect", "--format", "{{.State.Running}}", container).stdout.strip() != "true":
            raise AssertionError("Status exited before the history endpoint became usable")
        time.sleep(1)
    raise AssertionError("Status history did not contain the expected persisted checks")


def next_round_after(checks):
    remaining = max(timestamp for _, timestamp in checks.values()) + 1 - time.time()
    if remaining > 0:
        time.sleep(remaining)


def helper(mounts, command):
    args = ["run", "--rm", "--network", "none", "--read-only", "--user", "0:0"]
    for option in mounts:
        args.extend(["--mount", option])
    return docker(*args, "--entrypoint", "/bin/sh", image, "-ec", command).stdout.strip()


try:
    metadata = json.loads(docker("image", "inspect", image).stdout)[0]
    assert metadata["Config"].get("User") == service_user
    assert metadata["Config"]["WorkingDir"] == "/data"
    assert "/data" in metadata["Config"]["Volumes"]

    active = volume()
    first = start(active)
    original = history(first)
    identity(first, service_user)
    stop(first)
    next_round_after(original)
    second = start(active)
    restarted = history(second, original)
    identity(second, service_user)
    stop(second)

    # Model a stopped older container with a root-owned database and parent.
    legacy = volume()
    # Seed the file before starting the old service so Docker treats this as
    # an existing volume and uses its ownership instead of the image's.
    helper([mount(legacy)], "chown 0:0 /data && chmod 0755 /data && : > /data/status.db")
    old = start(legacy, "0:0")
    older_history = history(old)
    identity(old, "0:0")
    stop(old)

    # Stage the migration without changing the old volume. SQLite can rebuild
    # its shared-memory index if it was not present at shutdown.
    legacy_mount = mount(legacy, "/legacy", read_only=True)
    before = helper([legacy_mount], "sha256sum /legacy/status.db")
    migrated = volume()
    helper([legacy_mount, mount(migrated)], """
      test -f /legacy/status.db
      for file in status.db status.db-wal status.db-shm status.db-journal; do
        [ -f "/legacy/$file" ] || continue
        install -m 0600 -o 10001 -g 10001 "/legacy/$file" "/data/$file"
      done
    """)
    assert helper([legacy_mount], "sha256sum /legacy/status.db") == before

    next_round_after(older_history)
    upgraded = start(migrated)
    upgraded_history = history(upgraded, older_history)
    identity(upgraded, service_user)
    packages = docker("exec", upgraded, "apk", "info", "-v", "ca-certificates", "wget").stdout.splitlines()
    stop(upgraded)

    print("STATUS-CONTAINER-RUNTIME " + json.dumps({
        "image_id": metadata["Id"],
        "architecture": metadata["Architecture"],
        "default_user": service_user,
        "packages": packages,
        "components": len(original),
        "fresh_volume_checks": sum(count for count, _ in original.values()),
        "restart_volume_checks": sum(count for count, _ in restarted.values()),
        "legacy_volume_checks": sum(count for count, _ in older_history.values()),
        "staged_volume_checks": sum(count for count, _ in upgraded_history.values()),
        "legacy_database_unchanged": True,
        "service_read_only_root": True,
        "network": "none",
    }, sort_keys=True))
except Exception:
    for container in containers:
        logs = docker("logs", "--tail", "20", container, check=False)
        print(logs.stdout + logs.stderr, file=sys.stderr)
    raise
finally:
    for container in containers:
        docker("rm", "--force", container, check=False)
    for name in volumes:
        docker("volume", "rm", name, check=False)
