"""Replay #4 using a built dorothy executable. Uses only an isolated temp home."""
import datetime
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time


def verify(binary, root):
    data = root / "state"
    home = root / "home"
    home.mkdir()
    env = {
        key: os.environ[key]
        for key in ("SystemRoot", "WINDIR", "TEMP", "TMP", "LANG")
        if key in os.environ
    }
    env.update({
        "HOME": str(home), "USERPROFILE": str(home),
        "APPDATA": str(home), "LOCALAPPDATA": str(home),
        "DOROTHY_HOME": str(data), "PATH": str(home),
    })
    servers = []

    owner_env = dict(env)

    def cli(*args, owner=False):
        child = subprocess.run([binary, *args], env=owner_env if owner else env, text=True,
                               capture_output=True, timeout=12, check=True)
        return json.loads(child.stdout)

    def serve():
        proc = subprocess.Popen([binary, "serve"], env=env,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        servers.append(proc)
        return proc

    def wait_ready():
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            try:
                return cli("status")
            except subprocess.CalledProcessError:
                time.sleep(0.05)
        raise AssertionError("Core did not publish a ready local address")

    def take_owner_capability(process):
        line = process.stdout.readline().decode("ascii").strip()
        key, sep, value = line.partition("=")
        assert sep and key == "DOROTHY_OWNER_TOKEN" and "." in value
        owner_env[key] = value
        return value

    try:
        first, second = serve(), serve()
        wait_ready()
        descriptor = data / "ipc.json"
        before = descriptor.read_bytes()
        owner_pid = json.loads(before)["pid"]
        owner, loser = (first, second) if first.pid == owner_pid else (second, first)
        assert owner.pid == owner_pid
        owner_value = take_owner_capability(owner)
        assert owner_value.split(".")[1].encode("ascii") not in before
        settings = cli("settings", owner=True)
        assert settings["standalone"] and not settings["model_available"], settings
        assert loser.wait(timeout=9) != 0 and b"data directory in use" in loser.stderr.read()
        assert owner.poll() is None and descriptor.read_bytes() == before
        print("PASS: simultaneous serves produce one owner; the loser did not replace discovery")

        assert cli("message", "--text", "P2-02 durable note", owner=True)["status"] == "accepted"
        due = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(hours=1)
        cli("reminder", "add", "--when", due.isoformat(), "--text", "P2-02 future reminder")
        status = cli("status")
        assert status["status"]["pending_queue"] == 1, status
        assert not status["status"]["agent_connected"], status
        assert cli("stop", owner=True)["status"] == "stopping"
        assert owner.wait(timeout=8) == 0 and not descriptor.exists()
        print("PASS: local owner can configure nothing, accept a pending note, set a reminder and stop")

        config_path = data / "config.json"
        cfg = json.loads(config_path.read_text(encoding="utf-8"))
        cfg["harness"].update({"kind": "custom", "command": [binary, "--help"], "model": "configured-test-model"})
        config_path.write_text(json.dumps(cfg), encoding="utf-8")
        restarted = serve()
        wait_ready()
        restarted_value = take_owner_capability(restarted)
        assert restarted_value.split(".")[1] != owner_value.split(".")[1]
        assert not cli("settings", owner=True)["model_available"]
        status = cli("status")
        assert status["status"]["pending_queue"] == 1 and not status["status"]["agent_connected"], status
        history = cli("history", "recent")
        reminders = cli("reminder", "list")
        assert json.dumps(history).count("P2-02 durable note") == 1, history
        assert json.dumps(reminders).count("P2-02 future reminder") == 1, reminders
        assert cli("stop", owner=True)["status"] == "stopping"
        assert restarted.wait(timeout=8) == 0
        print("PASS: same-directory restart retains one pending note and one reminder without ACP")
    finally:
        for proc in servers:
            if proc.poll() is None:
                proc.kill()
                proc.wait()
            proc.stdout.close()
            proc.stderr.close()


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit("usage: python scripts/check-headless.py <built dorothy>")
    with tempfile.TemporaryDirectory(prefix="dorothy-headless-") as temp:
        verify(str(Path(sys.argv[1]).resolve(strict=True)), Path(temp))
