#!/usr/bin/env python3
"""Simulate upstream merges in the local Git object store without touching working trees.

Reads local Git refs/commits only: never checks out branches, modifies worktrees, or pushes.
"""
import argparse
import json
import subprocess
import sys
from pathlib import Path

PINS = {
    "CLIProxyAPI": [
        "283601de09c7221fdaf42007e41537ed8fe4fa51",
        "c4aacbfdb7c41613685b4f5be3c5f8c1686c6708",
        "c56f8f375c776490b31b39cf1a47a26456148bae",
    ],
    "cpamp": [
        "bf979792db14d58878091bcd80f646a7141a9443",
        "c4688187f27e668e1c96716bafb66f540b40976d",
        "f06380d6424bd1c1d200d95d0a0a7fc6cd714ee5",
    ],
}


def git(repo, *args, merge=False):
    proc = subprocess.run(["git", "-C", str(repo), *args], capture_output=True)
    if proc.returncode not in ((0, 1) if merge else (0,)):
        raise RuntimeError(proc.stderr.decode(errors="replace").strip())
    data = proc.stdout.decode("utf-8", errors="surrogateescape")
    return (proc.returncode, data) if merge else data.strip("\n")


def resolve_commit(repo, ref):
    proc = subprocess.run(
        ["git", "-C", str(repo), "rev-parse", "--verify", "--quiet", ref + "^{commit}"],
        capture_output=True,
    )
    if proc.returncode != 0:
        return None
    return proc.stdout.decode("utf-8", errors="surrogateescape").strip("\n")


def inspect(repo, left, right):
    a = resolve_commit(repo, left)
    b = resolve_commit(repo, right)
    if a is None:
        raise RuntimeError(f"missing commit ref in {repo}: {left}")
    if b is None:
        raise RuntimeError(f"missing commit ref in {repo}: {right}")
    base = git(repo, "merge-base", a, b)

    def paths(tip):
        raw_paths = git(repo, "diff", "--no-renames", "--name-only", "-z", base, tip)
        return set(filter(None, raw_paths.split("\0")))

    common = paths(a) & paths(b)
    ahead, behind = map(
        int, git(repo, "rev-list", "--left-right", "--count", a + "..." + b).split()
    )
    code, raw = git(
        repo,
        "merge-tree",
        "--write-tree",
        "--name-only",
        "--no-messages",
        "-z",
        a,
        b,
        merge=True,
    )
    tree, *files = raw.split("\0")
    conflicts = sorted(set(filter(None, files)))
    if not tree or bool(conflicts) != bool(code):
        raise RuntimeError("Unexpected merge-tree output. Check Git version and history.")
    return dict(
        fork=a,
        upstream=b,
        merge_base=base,
        fork_only=ahead,
        upstream_only=behind,
        merge_exit=code,
        overlap_count=len(common),
        conflict_count=len(conflicts),
        conflicts=conflicts,
        auto_merged_overlap=sorted(common - set(conflicts)),
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("root", type=Path, help="Workspace directory containing CLIProxyAPI and cpamp")
    parser.add_argument(
        "--refs",
        action="store_true",
        help="Compare HEAD against local upstream/main and upstream/dev refs instead of locked PINS",
    )
    parser.add_argument(
        "--gate",
        action="store_true",
        help="Exit with code 1 if either repository has conflicts against main; dev is warning-only",
    )
    parser.add_argument(
        "--out",
        type=Path,
        default=None,
        help="Optional output path to write the JSON sync report",
    )
    args = parser.parse_args()
    report = {}
    for name, pins in PINS.items():
        repo = args.root / name
        refs = ["HEAD", "upstream/main", "upstream/dev"] if args.refs else pins
        report[name] = {}
        for ref, branch in zip(refs[1:], ("main", "dev")):
            if branch == "dev" and resolve_commit(repo, ref) is None:
                print(
                    f"{name} {branch} WARN ref not found locally: {ref} (skipping dev warning check)",
                    file=sys.stderr,
                )
                report[name][branch] = {
                    "skipped": True,
                    "reason": f"ref not found locally: {ref}",
                    "overlap_count": 0,
                    "conflict_count": 0,
                    "conflicts": [],
                    "auto_merged_overlap": [],
                }
                continue
            item = inspect(repo, refs[0], ref)
            report[name][branch] = item
            print(name, branch, "overlap", item["overlap_count"], "conflicts", item["conflict_count"])
    if args.out is not None:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(json.dumps(report, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
    if args.gate and any(v["main"]["conflicts"] for v in report.values()):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
