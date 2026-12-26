#!/usr/bin/env python3
"""Compare memory-mcp binaries on the paths a user waits for.

  scripts/bench.py before=/path/old after=/path/new            # synthetic data
  scripts/bench.py before=... after=... --db copy.db --vault copy-of-vault

Everything runs in a throwaway home: HOME, TMPDIR, the DB and the vault are
temporary copies, and embeddings come from a local stub, so neither real data
nor a real Ollama is touched. Binaries take turns inside every round, so
background load hits them equally. The script also fails when two binaries
print different output for the same input.
"""
import argparse, http.server, json, os, random, shutil, socket, sqlite3, statistics
import subprocess, sys, tempfile, threading, time, urllib.request

DIM = 1024
PROMPTS = [
    "recall hook 逾時要怎麼處理，memory-mcp 的 sqlite 設定在哪",
    "幫我看 kubernetes deployment rollback 流程，之前部署失敗的紀錄",
    "資料庫連線池設定太小導致交易逾時，要調整哪個參數",
    "write a worktree cleanup script for merged branches",
    "這個專案的測試覆蓋率報表怎麼產生",
    "redis 快取失效策略與排程重試機制",
]
QUERIES = ["sqlite", "deployment rollback", "資料庫連線池", "worktree", "快取失效策略"]
WORDS = ("sqlite deployment rollback kubernetes worktree redis cache timeout retry branch merge hook recall index "
         "session token server client vector query trigger schema migration docker network latency profile").split()
CJK = ("資料庫連線池設定 交易逾時處理 快取失效策略 排程重試機制 測試覆蓋率報表 部署失敗紀錄 專案設定參數 分支合併流程 "
       "記憶檢索排序 筆記內文索引 使用者偏好 錯誤訊息格式 效能瓶頸分析 併發寫入鎖定").split()


def text(rng, n):
    return " ".join(rng.choice(CJK if rng.random() < 0.5 else WORDS) + rng.choice(["", "", "，", str(rng.randrange(999))])
                    for _ in range(n))


class Stub(http.server.BaseHTTPRequestHandler):
    """Minimal Ollama /api/embed: one deterministic vector per text."""
    protocol_version = "HTTP/1.1"

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        rng = random.Random(body["input"])
        data = json.dumps({"embeddings": [[round(rng.uniform(-1, 1), 4) for _ in range(DIM)]]}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *_):
        pass


def synthesize(root, binary, env):
    """2,500 memories (1,600 with embeddings) and 750 notes: the size of a year of daily use."""
    rng = random.Random(7)
    types = ["feedback", "til", "summary", "knowledge"]
    mems = [{"type": types[i % 4], "content": text(rng, rng.randrange(20, 160)), "tags": "bench",
             "project": f"proj{i % 12}" if i % 9 else "global"} for i in range(2500)]
    path = os.path.join(root, "mems.json")
    with open(path, "w") as f:
        json.dump(mems, f)
    subprocess.run([binary, "import", path], env=env, check=True, stdout=subprocess.DEVNULL)
    con = sqlite3.connect(env["MEMORY_MCP_DB"])
    con.execute("UPDATE memories SET created = strftime('%Y-%m-%dT%H:%M:%S', '2026-01-01', '+' || (id * 3) || ' hours')")
    con.commit()
    con.close()
    subprocess.run([binary, "reindex"], env=env, check=True, stdout=subprocess.DEVNULL)
    con = sqlite3.connect(env["MEMORY_MCP_DB"])
    con.execute("DELETE FROM memory_embeddings WHERE memory_id > 1600")
    con.commit()
    con.close()
    for i in range(750):
        d = os.path.join(env["MEMORY_MCP_OB"], f"area{i % 15}", f"topic{i % 60}")
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, f"{rng.choice(CJK)} {rng.choice(WORDS)} {i}.md"), "w") as f:
            f.write(f"---\ntitle: note {i}\ntags: [a, b]\n---\n" + text(rng, rng.randrange(50, 500)))


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class MCP:
    """One `serve --http` process and a session on it."""

    def __init__(self, binary, env):
        self.url = f"http://127.0.0.1:{free_port()}/mcp"
        self.proc = subprocess.Popen([binary, "serve", "--http", self.url[7:-4]], env=env, stderr=subprocess.DEVNULL)
        self.session = None
        for _ in range(200):
            try:
                self.rpc("initialize", {"protocolVersion": "2025-03-26", "capabilities": {},
                                        "clientInfo": {"name": "bench", "version": "0"}})
                return
            except OSError:
                time.sleep(0.05)
        sys.exit("server did not start")

    def rpc(self, method, params):
        req = urllib.request.Request(self.url, json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode(),
                                     {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
        if self.session:
            req.add_header("Mcp-Session-Id", self.session)
        with urllib.request.urlopen(req) as r:
            self.session = r.headers.get("Mcp-Session-Id") or self.session
            return r.read().decode()

    def tool(self, name, **args):
        return self.rpc("tools/call", {"name": name, "arguments": args})


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("binaries", nargs="+", metavar="name=path")
    ap.add_argument("--db", help="copy of a real DB (it is copied again, never written)")
    ap.add_argument("--vault", help="copy of a real vault")
    ap.add_argument("--rounds", type=int, default=15)
    ap.add_argument("--project", default="proj3", help="project name for the session-start hook")
    a = ap.parse_args()
    bins = dict(b.split("=", 1) for b in a.binaries)
    first = next(iter(bins.values()))

    root = tempfile.mkdtemp(prefix="memory-mcp-bench-")
    stub = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Stub)
    threading.Thread(target=stub.serve_forever, daemon=True).start()
    base = {"PATH": "/usr/bin:/bin", "MEMORY_MCP_OLLAMA_URL": f"http://127.0.0.1:{stub.server_port}",
            "MEMORY_MCP_OB": os.path.join(root, "vault"), "MEMORY_MCP_DB": os.path.join(root, "seed.db"),
            "HOME": root, "TMPDIR": root, "MEMORY_MCP_LLM_PROVIDER": "off"}
    os.makedirs(base["MEMORY_MCP_OB"])
    servers = {}
    try:
        if a.db:
            src = sqlite3.connect(f"file:{a.db}?mode=ro", uri=True)
            dst = sqlite3.connect(base["MEMORY_MCP_DB"])
            src.backup(dst)
            dst.close()
        if a.vault:
            shutil.copytree(a.vault, base["MEMORY_MCP_OB"], dirs_exist_ok=True)
        if not a.db:
            synthesize(root, first, base)
        subprocess.run([first, "ob-index"], env=base, check=True, stdout=subprocess.DEVNULL)
        con = sqlite3.connect(base["MEMORY_MCP_DB"])
        con.execute("PRAGMA wal_checkpoint(TRUNCATE)")
        con.close()

        # Each binary gets its own DB copy and temp dir; the vault is shared and read-only.
        envs = {}
        for name in bins:
            home = os.path.join(root, name)
            cwd = os.path.join(home, a.project)
            os.makedirs(cwd)
            shutil.copy(base["MEMORY_MCP_DB"], os.path.join(home, "m.db"))
            envs[name] = dict(base, HOME=home, TMPDIR=home, MEMORY_MCP_DB=os.path.join(home, "m.db"))
            subprocess.run([bins[name], "stats"], env=envs[name], check=True, stdout=subprocess.DEVNULL)
            servers[name] = MCP(bins[name], envs[name])

        def cli(name, *args, stdin=""):
            return subprocess.run([bins[name], *args], env=envs[name], input=stdin, text=True, capture_output=True).stdout

        def recall(name, i, warm):
            if not warm:  # the note list cache lives 60 s, so most real prompts find it expired
                shutil.rmtree(os.path.join(envs[name]["TMPDIR"], "memory-mcp"), ignore_errors=True)
            return cli(name, "recall", "--hook", stdin=json.dumps(
                {"session_id": f"s{i}-{warm}", "cwd": os.path.join(envs[name]["HOME"], a.project), "prompt": PROMPTS[i % len(PROMPTS)]}))

        def start(name, i):
            return cli(name, "context", "--hook", stdin=json.dumps(
                {"session_id": f"c{i}", "cwd": os.path.join(envs[name]["HOME"], a.project), "source": "startup"}))

        q = lambda i: QUERIES[i % len(QUERIES)]
        cases = {
            "prompt hook, note list expired": lambda n, i: recall(n, i, False),
            "prompt hook, note list cached": lambda n, i: recall(n, i, True),
            "session start hook": start,
            "CLI search": lambda n, i: cli(n, "search", "--compact", q(i)),
            "CLI list": lambda n, i: cli(n, "list", "-n", "5"),
            "CLI ob-search": lambda n, i: cli(n, "ob-search", q(i)),
            "process start (--version)": lambda n, i: cli(n, "--version")[:0],
            "floor: /usr/bin/true": lambda n, i: subprocess.run(["/usr/bin/true"]).returncode,
            "consolidate plan (summaries)": lambda n, i: cli(n, "consolidate", "--all", "--type", "summary"),
            "MCP memory_search": lambda n, i: servers[n].tool("memory_search", query=q(i)),
            "MCP memory_context": lambda n, i: servers[n].tool("memory_context", project=a.project),
            "MCP ob_search": lambda n, i: servers[n].tool("ob_search", query=q(i)),
            "MCP memory_list": lambda n, i: servers[n].tool("memory_list"),
        }
        times, bad = {}, []
        for case, fn in cases.items():
            t = times[case] = {n: [] for n in bins}
            rounds = min(a.rounds, 3) if case.startswith("consolidate") else a.rounds  # takes seconds, not milliseconds
            for i in range(-1, rounds):  # round -1 warms up and is not counted
                order = list(bins) if i % 2 else list(bins)[::-1]
                out = {}
                for n in order:
                    s = time.perf_counter()
                    out[n] = fn(n, max(i, 0))
                    if i >= 0:
                        t[n].append((time.perf_counter() - s) * 1000)
                if len(set(out.values())) > 1:
                    bad.append((case, i, out))
    finally:
        for s in servers.values():
            s.proc.kill()
        stub.shutdown()
        shutil.rmtree(root, ignore_errors=True)

    # The minimum is the steadier number on a busy machine; the median shows what load adds.
    names = list(bins)
    for label, stat in (("minimum", min), ("median", statistics.median)):
        print(f"{label + ' ms':32}" + "".join(f"{n:>10}" for n in names) + ("   speedup" if len(names) > 1 else ""))
        for c, t in times.items():
            m = {n: stat(v) for n, v in t.items()}
            print(f"{c:32}" + "".join(f"{m[n]:10.2f}" for n in names) +
                  (f"{m[names[0]] / m[names[-1]]:9.1f}x" if len(names) > 1 else ""))
        print()
    for case, i, out in bad[:3]:
        print(f"\nOUTPUT DIFFERS: {case}, round {i}", *(f"--- {n}\n{o}" for n, o in out.items()), sep="\n")
    if bad:
        sys.exit(f"{len(bad)} rounds printed different output")


main()
