"""直调进程测同一热 daemon 上逐条执行与一批执行的端到端延迟；不用 shell 管道。"""
import datetime
import json
import os
from pathlib import Path
import platform
import statistics
import subprocess
import sys
import tempfile
import time


def main():
    if os.environ.get("WINBASH_SESSION"):
        raise SystemExit("请在 winbash 会话外运行，避免走嵌套本地路径")
    exe = str(Path(sys.argv[1] if len(sys.argv) > 1 else "winbash.exe").resolve(strict=True))
    with tempfile.TemporaryDirectory() as work:
        endpoint = str(Path(work) / "bench.port")

        def call(*args, data=None):
            result = subprocess.run([exe, "--endpoint", endpoint, *args], input=data,
                                    capture_output=True, timeout=60)
            if result.returncode or result.stderr:
                raise RuntimeError((result.returncode, result.stderr))
            return result.stdout

        count = 100
        script = "echo ok"
        payload = json.dumps([script] * count).encode("utf-8")
        samples = {"single": [], "batch": []}
        try:
            call("-c", script)  # 首次自动拉起不计入热路径
            if not Path(endpoint).is_file():
                raise RuntimeError("没有独立端点，结果无效")
            for i in range(6):
                # 首轮同时预热两条路径，之后交替顺序。校验结果不计时。
                for mode in (("batch", "single") if i % 2 else ("single", "batch")):
                    start = time.perf_counter_ns()
                    if mode == "single":
                        rows = [call("-c", script) for _ in range(count)]
                    else:
                        raw = call("--batch", data=payload)
                    elapsed = (time.perf_counter_ns() - start) / 1e6 / count
                    if mode == "batch":
                        items = json.loads(raw)
                        if any(row["exit"] or row["errors"] for row in items):
                            raise RuntimeError("批内有错误")
                        rows = [row["stdout"].encode("utf-8") for row in items]
                    if rows != [b"ok\n"] * count:
                        raise RuntimeError("结果不一致")
                    if i:
                        samples[mode].append(elapsed)
            print(datetime.date.today(), platform.processor(), f"count={count} rounds=5")
            for mode, values in samples.items():
                print(f"{mode}: {statistics.median(values):.3f} ms/script (median)")
        finally:
            if Path(endpoint).is_file():
                call("--stop")


if __name__ == "__main__":
    main()
