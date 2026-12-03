#!/usr/bin/env python3
"""Whole-program dead-code gate (x/tools deadcode, pinned).

Runs `deadcode -json -test ./...`: the analysis roots are the production main
package and every test executable. A function is reported only when no call
path from any of those roots reaches it, so test-only helpers (testutil, fixed
clocks, fixtures) are not false positives, while a production function that
only other dead functions call is still caught.

Findings must be classified (docs/agents/dead-code.md). Confirmed false
positives or deliberately retained seams go to scripts/deadcode-allow.txt as
`<path> <symbol> <reason>`; every entry must still be reported, so stale
exceptions fail the gate and the list can only shrink.

The x/tools version is pinned here (one place, like golangci-lint): v0.49.0 is
the newest release whose go.mod still declares go 1.25, matching the toolchain
CI pins. Newer releases require go 1.26 and would silently upgrade the
toolchain on the runner. The tool is fetched with `go run`; it is a build-time
tool, not a module dependency of the server binary.
"""

from __future__ import annotations

import json
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
ALLOWLIST = ROOT / "scripts" / "deadcode-allow.txt"
DEADCODE = "golang.org/x/tools/cmd/deadcode@v0.49.0"
TIMEOUT_SECONDS = 900


def normalize_path(path: str) -> str:
    path = path.strip().replace("\\", "/")
    while path.startswith("./"):
        path = path[2:]
    candidate = Path(path)
    if candidate.is_absolute():
        try:
            return candidate.resolve().relative_to(ROOT).as_posix()
        except ValueError:
            return candidate.as_posix()
    return path


def fail(message: str) -> int:
    print("deadcode: " + message, file=sys.stderr)
    return 1


def read_allowlist() -> dict[tuple[str, str], str]:
    allowed: dict[tuple[str, str], str] = {}
    if not ALLOWLIST.is_file():
        return allowed
    for number, raw in enumerate(ALLOWLIST.read_text(encoding="utf-8").splitlines(), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split(maxsplit=2)
        where = "scripts/deadcode-allow.txt:%d" % number
        if len(parts) != 3:
            raise SystemExit(fail(f'{where}: 需要 "<path> <symbol> <reason>"，实际是 {line!r}'))
        path, symbol, reason = parts
        key = (normalize_path(path), symbol)
        if key in allowed:
            raise SystemExit(fail(f"{where}: 重复的条目 {key[0]} {key[1]}"))
        if not reason.strip():
            raise SystemExit(fail(f"{where}: 缺少理由（为什么要保留这个不可达函数）"))
        allowed[key] = reason
    return allowed


def run_deadcode() -> dict[tuple[str, str], str]:
    try:
        proc = subprocess.run(
            ["go", "run", DEADCODE, "-json", "-test", "./..."],
            cwd=str(ROOT),
            capture_output=True,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=TIMEOUT_SECONDS,
        )
    except FileNotFoundError:
        raise SystemExit(fail("找不到 go 命令；先把 Go 1.25 toolchain 放进 PATH"))
    except subprocess.TimeoutExpired:
        raise SystemExit(fail(f"deadcode 超过 {TIMEOUT_SECONDS}s 未完成"))

    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout).strip().splitlines()[-20:]
        raise SystemExit(fail("deadcode 运行失败（相对路径的包无法加载？）：\n" + "\n".join(detail)))

    raw = proc.stdout.strip()
    try:
        packages = json.loads(raw) if raw else []
    except json.JSONDecodeError as exc:
        raise SystemExit(fail(f"deadcode 的 -json 输出无法解析（版本变了？）：{exc}\n{raw[:2000]}"))
    if packages is None:
        packages = []
    if not isinstance(packages, list):
        raise SystemExit(fail("deadcode 的 -json 输出不是包数组"))

    findings: dict[tuple[str, str], str] = {}
    for pkg in packages:
        if not isinstance(pkg, dict):
            raise SystemExit(fail("deadcode 的 -json 包记录不是对象"))
        for fn in pkg.get("Funcs") or []:
            position = fn.get("Position") or {}
            file = position.get("File")
            symbol = str(fn.get("Name") or "").strip()
            if not file or not symbol:
                raise SystemExit(fail("deadcode 的 -json 记录缺少文件或符号"))
            path = normalize_path(str(file))
            where = f'{path}:{position.get("Line", 0)}:{position.get("Col", 0)}'
            findings.setdefault((path, symbol), f"{where}: unreachable func: {symbol}")
    return findings


def main() -> int:
    allowed = read_allowlist()
    findings = run_deadcode()

    new = [line for key, line in sorted(findings.items()) if key not in allowed]
    stale = [key for key in sorted(allowed) if key not in findings]

    if new:
        print("deadcode: 发现未登记分类的不可达函数：", file=sys.stderr)
        for line in new:
            print("  " + line, file=sys.stderr)
        print("", file=sys.stderr)
        print("先按 docs/agents/dead-code.md 分类：真死代码应删除；路由注册/反射误报", file=sys.stderr)
        print("或有 ADR/工单支撑的接缝才进 scripts/deadcode-allow.txt（每条写理由）。", file=sys.stderr)

    if stale:
        print("deadcode: 允许清单里有已不再报告的条目，删掉它们：", file=sys.stderr)
        for path, symbol in stale:
            print(f"  {path} {symbol} — {allowed[(path, symbol)]}", file=sys.stderr)

    if new or stale:
        return 1

    if findings:
        print(f"deadcode: {len(findings)} 个已分类的不可达函数，无新增 — OK")
    else:
        print("deadcode: 0 个不可达函数 — OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
