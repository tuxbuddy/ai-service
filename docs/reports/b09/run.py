"""Replay only the pre-reviewed B09 requests on an offline, local llama-server."""
import argparse
import datetime
import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import threading
import time

HOST = "127.0.0.1"
MODEL = "Qwen3-4B-Q4_K_M"
WEIGHT_HASH = "7485fe6f11af29433bc51cab58009521f205840f5b4ae3a32fa7f92e8534fdf5"
CORPUS = Path(__file__).resolve().parents[3] / "internal/diag/eval/testdata/b09"
FILES = {
    "cgroup-cpu-throttling.json": "9708c198501be7f8406ca0d607a054777c2e287e6cdfb41c2ca194999ee242b3",
    "oom-kill.json": "2451198de6d379445d1c57db5aff1c1df79cdd849a47bfb27e3e2d8cc8da72c1",
    "write-latency-backend-storage.json": "b02ae71ef75ab75cb161684c8fff028623da403cef8cba5d46f6d09c1eee66d3",
}
# The request body includes the chosen model, system prompt and only the
# reviewed numeric projection. The case IDs in this list never cross the relay.
REQUESTS = [
    ("cgroup-cpu-throttling", "0c3a3b825a75570e56f6bdc0fcaeccf938723cb16b047650b294b8841a88229b"),
    ("cgroup-cpu-throttling-counter", "9795aaabfedad172460aa0b9ae0af5cd7fb11e00b12557b1e52ed2249131c863"),
    ("cgroup-cpu-throttling-conflict", "f3abed0f8f2e092277098a1db3b182d2919759bc7fc3f0f30055cd135c97c4e5"),
    ("cgroup-cpu-throttling-stale", "477d22d0e7d88126aa552eb3d515ed143d64afddbbfc8fd9bb360959a4036aa8"),
    ("oom-kill", "077a7bcd183c2d22f8ca1e2f093532b8c944d83b5d24bf0945e41a07b9c2bf50"),
    ("oom-kill-counter", "d09ea35327aab46e9f0766f5c17f090bb98cc7fdf48a5cbc7c056b743dbac345"),
    ("oom-kill-conflict", "84208a96d2edb3b7a007909bf24be9a4d0970d63c60e2b31c5c0b2e534d376e8"),
    ("oom-kill-stale", "6d24ccb3a1c28387b0a4e79527dcb29a2007ebffac0a4791bbc11f61c9f87b21"),
    ("write-latency-backend-storage", "706636d1dccb83e1265f486c4e4e2bc2b71f013f55b203cd9d2238105df0ec3d"),
    ("write-latency-backend-storage-counter", "20aef135f5aaa855b57d98b2f251ac12f98bed4c7431062a42a44c906f120a53"),
    ("write-latency-backend-storage-conflict", "f1c4d2d7ac36f64671208ef73b67157c382e1b44ad18effb91c147d7118055c6"),
    ("write-latency-backend-storage-stale", "c78e281fbb1a9919b18f5c4988751c84b89678940b0a412be5fdeaf7516d64ed"),
]
OPTIONS = [
    "--offline", "--alias", MODEL, "--n-gpu-layers", "0", "--device", "none",
    "--load-mode", "mmap", "--no-repack",
    "--fit", "off", "--threads", "2", "--threads-batch", "2", "--parallel", "1",
    "--ctx-size", "4096", "--ubatch-size", "128", "--seed", "42", "--temp", "0", "--n-predict", "512",
    "--reasoning", "off", "--chat-template-kwargs", '{"enable_thinking":false}',
    "--jinja", "--no-cache-prompt", "--cache-ram", "0", "--no-context-shift",
    "--no-ui", "--no-slots", "--threads-http", "2", "--no-mmproj", "--timeout", "600",
]


def digest(data):
    return hashlib.sha256(data).hexdigest()


def save(path, data):
    path.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def relay(client_key, server_key, port, records, out):
    class Capture(http.server.BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_POST(self):
            if (self.headers.get("Authorization") != "Bearer " + client_key
                    or self.path != "/v1/chat/completions" or len(records) >= len(REQUESTS)):
                self.send_error(403)
                return
            case, approved = REQUESTS[len(records)]
            size = self.headers.get("Content-Length", "")
            if not size.isdecimal() or len(size) > 5 or not 0 < int(size) < 65536:
                self.send_error(400)
                return
            raw = self.rfile.read(int(size))
            if digest(raw) != approved:
                self.send_error(403)
                return
            prompt, obs = json.loads(raw)["messages"]
            record = dict(id=case, wire_body_sha256=digest(raw),
                          prompt_sha256=digest(prompt["content"].encode()),
                          observations_sha256=digest(obs["content"].encode()),
                          started_utc=datetime.datetime.now(datetime.timezone.utc).isoformat())
            records.append(record)
            conn = http.client.HTTPConnection(HOST, port, timeout=570)
            try:
                start = time.monotonic()
                conn.request("POST", self.path, body=raw, headers={
                    "Content-Type": "application/json", "Authorization": "Bearer " + server_key})
                reply = conn.getresponse()
                raw_reply = reply.read(4 << 20)
                record.update(http_status=reply.status, duration_s=round(time.monotonic() - start, 3))
                if reply.status != 200:
                    raise ValueError("model call failed")
                data = json.loads(raw_reply)
                choice = data["choices"][0]
                answer = choice["message"]["content"]
                if not isinstance(answer, str) or any(x in answer for x in (client_key, server_key, "<think>", "</think>")):
                    raise ValueError("unexpected model output")
                # Only public response content goes back to the unmodified evaluator.
                record.update(answer=answer, output_sha256=digest(answer.encode()),
                              finish=choice["finish_reason"], tokens=data.get("usage", {}))
                content = json.dumps({"choices": [{"message": {"role": "assistant", "content": answer}}]}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(content)))
                self.end_headers()
                self.wfile.write(content)
            except (OSError, ValueError, TypeError, KeyError, IndexError, http.client.HTTPException) as error:
                record["error"] = type(error).__name__
                self.send_error(502)
            finally:
                conn.close()
                save(out / "responses.json", records)
                print(case, record.get("error", record.get("finish")), record.get("duration_s"), flush=True)

    return Capture


def wait_for_model(server, port, key):
    deadline = time.monotonic() + 360
    while time.monotonic() < deadline and server.poll() is None:
        check = http.client.HTTPConnection(HOST, port, timeout=3)
        try:
            check.request("GET", "/readyz", headers={"Authorization": "Bearer " + key})
            if check.getresponse().status == 200 and server.poll() is None:
                return
        except (OSError, http.client.HTTPException):
            pass
        finally:
            check.close()
        time.sleep(1)
    raise RuntimeError("local model did not become ready")


def run(args):
    if {p.name: digest(p.read_bytes()) for p in CORPUS.glob("*.json")} != FILES:
        raise ValueError("unreviewed corpus or answer key")
    with args.weights.open("rb") as f:
        if hashlib.file_digest(f, "sha256").hexdigest() != WEIGHT_HASH:
            raise ValueError("unexpected GGUF digest")
    os.umask(0o077)
    args.out.mkdir(mode=0o700)
    out = args.out.resolve()
    with socket.socket() as probe:
        probe.bind((HOST, 0))
        port = probe.getsockname()[1]
    server_key, client_key = secrets.token_hex(24), secrets.token_hex(24)
    with tempfile.TemporaryDirectory() as private:
        auth = Path(private) / "auth"
        auth.write_text(server_key + "\n", encoding="ascii")
        env = dict(PATH="/usr/bin:/bin:/usr/sbin:/sbin", LC_ALL="C", TZ="UTC", TMPDIR=private,
                   HOME=private, VECLIB_MAXIMUM_THREADS="2", OMP_NUM_THREADS="2", NO_PROXY=HOST)
        base = [args.diageval.resolve(), "-corpus", CORPUS]
        subprocess.run([*base, "-mode", "fake", "-out", out / "replay.json"],
                       env=env, check=True, timeout=60)
        options = OPTIONS.copy()
        if args.metal:
            options[options.index("--device") + 1] = "MTL0"
            options[options.index("--n-gpu-layers") + 1] = "all"
        save(out / "params.json", options)
        records = []
        server = subprocess.Popen(["/usr/bin/nice", "-n", "15", args.server.resolve(),
                                   "--host", HOST, "--port", str(port), "--api-key-file", auth,
                                   "--model", args.weights.resolve(), *options], env=env,
                                  stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            wait_for_model(server, port, server_key)
            handler = relay(client_key, server_key, port, records, out)
            with http.server.HTTPServer((HOST, 0), handler) as proxy:
                thread = threading.Thread(target=proxy.serve_forever, daemon=True)
                thread.start()
                try:
                    endpoint = f"http://{HOST}:{proxy.server_port}/v1"
                    subprocess.run([*base, "-mode", "blind", "-llm-model", MODEL,
                                    "-llm-base-url", endpoint, "-llm-timeout", "600s",
                                    "-out", out / "blind.json", "-coverage-replay",
                                    "-coverage-out", out / "coverage.json"],
                                   env=dict(env, DIAGEVAL_LLM_API_KEY=client_key), check=True, timeout=7600)
                finally:
                    proxy.shutdown()
                    thread.join()
        finally:
            if server.poll() is None:
                server.terminate()
                try:
                    server.wait(timeout=35)
                except subprocess.TimeoutExpired:
                    server.kill()
                    server.wait()
    if len(records) != len(REQUESTS) or any("error" in r for r in records):
        raise RuntimeError("incomplete run, retain failures and check inputs and runtime")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("diageval", "server", "weights", "out"):
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--metal", action="store_true", help="use the first Apple Metal device")
    run(parser.parse_args())
