"""从 winbash/ 打包通过 smoke 的 exe；不触发构建、不创建 Release。"""

import hashlib
import json
import os
from pathlib import Path
import subprocess
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo


# 固定条目时间与主机平台元数据：同一份输入和同一 Python/zlib 工具链
# 无论在哪台主机、何时打包都应生成相同 ZIP 字节（可复现构建）。
FIXED_ZIP_TIME = (1980, 1, 1, 0, 0, 0)


def add_member(zf, name, data):
    info = ZipInfo(name, date_time=FIXED_ZIP_TIME)
    info.compress_type = ZIP_DEFLATED
    info.create_system = 3  # Unix，避免 Windows/Linux 主机写出的头不同
    info.external_attr = 0o100644 << 16
    zf.writestr(info, data, compress_type=ZIP_DEFLATED, compresslevel=9)


def go(*args):
    return subprocess.check_output(["go", *args], encoding="utf-8").strip()


def package():
    binary = Path(os.environ.get("WINBASH_BINARY", "winbash.exe"))
    goarch = os.environ.get("WINBASH_GOARCH", "amd64")
    artifact_stem = os.environ.get("WINBASH_ARTIFACT_STEM")
    info = json.loads(go("version", "-m", "-json", str(binary)))
    settings = {entry["Key"]: entry["Value"] for entry in info["Settings"]}
    revision = os.environ["GITHUB_SHA"]
    if (info["Path"] != "winbash/cmd/winbash"
            or settings.get("GOOS") != "windows"
            or settings.get("GOARCH") != goarch
            or settings.get("vcs.revision") != revision
            or settings.get("vcs.modified") != "false"):
        raise SystemExit("winbash.exe 的目标平台、提交或干净工作树检查失败")

    # 依赖从实际链接的模块取，go list 会返回本地补丁版 mvdan/sh 的目录。
    files = {
        "winbash.exe": binary,
        "README.md": Path("README.md"),
        "已知差异与限制.md": Path("已知差异与限制.md"),
        "LICENSE": Path("../LICENSE"),
        "licenses/go/LICENSE": Path(go("env", "GOROOT")) / "LICENSE",
    }
    for dep in info.get("Deps", []):
        name = dep["Path"]
        directory = go("list", "-m", "-f", "{{.Dir}}", name)
        if not directory:
            raise SystemExit(f"找不到依赖目录: {name}")
        files[f"licenses/{name}/LICENSE"] = Path(directory) / "LICENSE"

    sbom = Path("SBOM-go-modules.json")
    if sbom.is_file():
        files["SBOM-go-modules.json"] = sbom
    payloads = {name: source.read_bytes() for name, source in files.items()}
    payloads["VERSION.txt"] = f"{revision}\n{info['GoVersion']}\nwindows/{goarch}\n".encode("utf-8")
    if sbom.is_file() and "SBOM-go-modules.json" not in payloads:
        raise SystemExit("SBOM-go-modules.json 未加入打包内容")

    out = Path(os.environ["RUNNER_TEMP"]) / "winbash-package"
    out.mkdir()  # 不复用旧目录，避免上传另一次构建的残留。
    archive = out / ((artifact_stem or f"winbash-windows-{goarch}-{revision[:12]}") + ".zip")
    names = sorted(payloads)
    with ZipFile(archive, "x", ZIP_DEFLATED) as package_zip:
        for name in names:
            add_member(package_zip, name, payloads[name])

    with ZipFile(archive) as package_zip:
        if (package_zip.testzip()
                or package_zip.namelist() != names
                or package_zip.read("winbash.exe") != payloads["winbash.exe"]):
            raise SystemExit("压缩包校验失败")
    checksum = hashlib.sha256(archive.read_bytes()).hexdigest()
    line = f"{checksum}  {archive.name}\n"
    archive.with_suffix(".zip.sha256").write_bytes(line.encode("ascii"))
    print(line, end="")


if __name__ == "__main__":
    package()
