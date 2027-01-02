#!/usr/bin/env python3
"""Two-layer custom bundle manifest builder, OCI verifier, and Compose renderer (Stage 6 / T10).

Layer 1 (pre-build input lock): binds both fork commits, upstream baselines,
per-arch custom CPA archive/executable/LICENSE SHA-256 digests, required
capabilities, SQLite migration version, and fail-closed build policy.

Layer 2 (post-build release receipt): binds Layer 1 input lock digest to final
multi-arch OCI image digest, per-platform digests, compatibility summary,
digest-pinned docker-compose.custom.yml, and previous paired rollback reference.
"""

from __future__ import annotations

import argparse
import gzip
import hashlib
import importlib.util
import io
import json
import re
import struct
import sys
import tarfile
from datetime import datetime
from pathlib import Path, PurePosixPath

evidence_spec = importlib.util.spec_from_file_location("image_evidence", Path(__file__).with_name("image-evidence.py"))
image_evidence = importlib.util.module_from_spec(evidence_spec)
assert evidence_spec is not None and evidence_spec.loader is not None
evidence_spec.loader.exec_module(image_evidence)

SCHEMA_VERSION = 1
LAYER_INPUT_LOCK = "pre-build-input-lock"
LAYER_RELEASE_RECEIPT = "post-build-release-receipt"
BUNDLE_FLAVOR = "full-custom"
CPA_SOURCE_TYPE = "custom-pinned"
SQLITE_EXT_MIGRATION_VERSION = 3
REQUIRED_CAPABILITIES = (
    "lease_guard_v1",
    "diagnostic_binding_v1",
    "group_binding_guard_v1",
)
RUNTIME_COMPAT_REQUIRED_CAPABILITIES = REQUIRED_CAPABILITIES + (
    "excluded_models_override_v1",
    "subscription_session_headers_v1",
)
PLATFORMS = ("linux/amd64", "linux/arm64")
PLATFORM_SPECS = {
    "linux/amd64": {
        "goos": "linux",
        "goarch": "amd64",
        "asset_arch": "amd64",
        "elf_machine": 62,
    },
    "linux/arm64": {
        "goos": "linux",
        "goarch": "arm64",
        "asset_arch": "aarch64",
        "elf_machine": 183,
    },
}
PLATFORM_ARCH = {
    "linux/amd64": "amd64",
    "linux/arm64": "arm64",
}
ELF_MACHINE = {
    "linux/amd64": 62,
    "linux/arm64": 183,
}
OFFICIAL_CPAMP_IMAGE_REPOS = ("seakee/cpamp", "docker.io/seakee/cpamp")
OFFICIAL_CPA_REPO = "https://github.com/router-for-me/CLIProxyAPI"
DEFAULT_CPAMP_UPSTREAM_BASE = "c4688187f27e668e1c96716bafb66f540b40976d"
DEFAULT_CPA_UPSTREAM_BASE = "c4aacbfdb7c41613685b4f5be3c5f8c1686c6708"
COMPOSE_FILENAME = "docker-compose.custom.yml"

SHA_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
HEX_SHA_RE = re.compile(r"^[0-9a-f]{64}$")
COMMIT_RE = re.compile(r"^[0-9a-f]{40}$")
VERSION_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$")
BUILD_DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$")
GLIBC_ABI_PROFILE_RE = re.compile(r"^glibc-[0-9]+(?:\.[0-9]+)+-plugin$")
PINNED_IMAGE_REF_RE = re.compile(
    r"^([A-Za-z0-9][A-Za-z0-9._/-]*\/[A-Za-z0-9._-]+):([A-Za-z0-9][A-Za-z0-9._+-]{0,127})@(sha256:[0-9a-f]{64})$"
)
INDEX_TYPE = "application/vnd.oci.image.index.v1+json"
MANIFEST_TYPE = "application/vnd.oci.image.manifest.v1+json"
DOCKER_INDEX_TYPE = "application/vnd.docker.distribution.manifest.list.v2+json"
DOCKER_MANIFEST_TYPE = "application/vnd.docker.distribution.manifest.v2+json"
CONFIG_TYPE = "application/vnd.oci.image.config.v1+json"
LAYER_GZIP = "application/vnd.oci.image.layer.v1.tar+gzip"
LAYER_TAR = "application/vnd.oci.image.layer.v1.tar"
MAX_BLOB = 512 * 1024 * 1024
MAX_FILE = 128 * 1024 * 1024
MAX_UNCOMPRESSED_LAYER = 768 * 1024 * 1024

REQUIRED_CUSTOM_OCI_PATHS = (
    "/usr/local/bin/cpamp-launcher",
    "/usr/local/bin/cpamp",
    "/usr/local/bin/cpamp-ingress",
    "/usr/local/bin/cpamp-runtime-supervisor",
    "/usr/local/bin/cli-proxy-api",
    "/usr/local/share/cpamp/runtime/cpa-artifact.json",
    "/usr/local/share/cpamp/runtime/config.seed.yaml",
    "/usr/local/share/licenses/cpamp/LICENSE",
    "/usr/local/share/licenses/cli-proxy-api/LICENSE",
    image_evidence.INVENTORY,
    image_evidence.PROVENANCE,
    image_evidence.SOURCE_INVENTORY,
    image_evidence.BASE_ABI,
    image_evidence.LAYOUTS["image"]["webManifest"],
)


def require(condition: bool, message: str) -> None:
    if not condition:
        raise ValueError(message)


def sha256_hex(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_digest(data: bytes) -> str:
    return "sha256:" + sha256_hex(data)


def canonical_bytes(value: dict) -> bytes:
    return (json.dumps(value, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")


def validate_hex_sha256(value: str, label: str) -> str:
    require(
        isinstance(value, str) and HEX_SHA_RE.fullmatch(value) is not None,
        f"invalid {label}: expected 64-hex SHA-256, got {value!r}",
    )
    return value


def validate_abi_profile(abi_profile: str, label: str = "abi_profile") -> tuple[str, bool]:
    """Validate custom CPA ABI profile and return (profile, expected_cgo_enabled)."""
    require(isinstance(abi_profile, str) and abi_profile.strip() != "", f"missing {label}")
    if abi_profile == "static-no-plugin":
        return abi_profile, False
    if GLIBC_ABI_PROFILE_RE.fullmatch(abi_profile) is not None:
        return abi_profile, True
    raise ValueError(f"unsupported {label}: {abi_profile!r}")


def validate_build_date(build_date: str, label: str = "build_date") -> str:
    require(
        isinstance(build_date, str) and BUILD_DATE_RE.fullmatch(build_date) is not None,
        f"{label} must be UTC RFC3339 (YYYY-MM-DDTHH:MM:SSZ), got {build_date!r}",
    )
    datetime.strptime(build_date, "%Y-%m-%dT%H:%M:%SZ")
    return build_date


def cpa_archive_filename(version: str, platform: str) -> str:
    validate_version(version, "cpa.version")
    require(platform in PLATFORM_SPECS, f"unsupported platform: {platform!r}")
    spec = PLATFORM_SPECS[platform]
    return f"CLIProxyAPI-custom_{version}_{spec['goos']}_{spec['asset_arch']}.tar.gz"


def _read_safe_targz_entries(archive_path: Path) -> tuple[dict[str, bytes], dict[str, int]]:
    entries: dict[str, bytes] = {}
    modes: dict[str, int] = {}
    with tarfile.open(archive_path, mode="r:gz") as tf:
        for member in tf.getmembers():
            raw = member.name
            require(isinstance(raw, str) and raw, f"empty archive member path in {archive_path.name}")
            require(
                not raw.startswith("/")
                and not raw.startswith("./")
                and "\\" not in raw
                and raw not in (".", ".."),
                f"unsafe archive member path {raw!r} in {archive_path.name}",
            )
            parts = PurePosixPath(raw).parts
            require(
                parts and all(part not in ("", ".", "..") for part in parts),
                f"unsafe archive member traversal {raw!r} in {archive_path.name}",
            )
            require(member.isreg(), f"non-regular archive member {raw!r} in {archive_path.name}")
            require(raw not in entries, f"duplicate archive member {raw!r} in {archive_path.name}")
            extracted = tf.extractfile(member)
            require(extracted is not None, f"unreadable archive member {raw!r} in {archive_path.name}")
            entries[raw] = extracted.read()
            modes[raw] = member.mode
    return entries, modes


def verify_cpa_inputs(
    *,
    cpa_dir: Path,
    expected_manifest_sha256: str,
    expected_source_repo: str,
    expected_source_commit: str,
    expected_version: str,
    expected_abi_profile: str,
    expected_archive_sha256: dict[str, str],
    expected_executable_sha256: dict[str, str],
    expected_license_sha256: str,
) -> dict:
    """Fail-closed pre-lock verifier for real custom CPA release archives and manifests."""
    cpa_dir = Path(cpa_dir).resolve()
    expected_manifest_sha256 = validate_hex_sha256(expected_manifest_sha256, "cpa_manifest_sha256")
    expected_source_repo = image_evidence.validate_custom_cpa_repo(expected_source_repo)
    expected_source_commit = validate_commit(expected_source_commit, "cpa_source_commit")
    expected_version = validate_version(expected_version, "cpa_version")
    expected_abi_profile, expected_cgo = validate_abi_profile(expected_abi_profile, "cpa_abi_profile")
    expected_license_sha256 = validate_hex_sha256(expected_license_sha256, "cpa_license_sha256")
    require(
        type(expected_archive_sha256) is dict and set(expected_archive_sha256.keys()) == set(PLATFORMS),
        "expected_archive_sha256 must specify exact linux/amd64 and linux/arm64",
    )
    require(
        type(expected_executable_sha256) is dict and set(expected_executable_sha256.keys()) == set(PLATFORMS),
        "expected_executable_sha256 must specify exact linux/amd64 and linux/arm64",
    )
    for plat in PLATFORMS:
        validate_hex_sha256(expected_archive_sha256[plat], f"expected_archive_sha256[{plat}]")
        validate_hex_sha256(expected_executable_sha256[plat], f"expected_executable_sha256[{plat}]")

    top_manifest_path = cpa_dir / "cpa-custom-archives-manifest.json"
    checksums_path = cpa_dir / "checksums.txt"
    require(top_manifest_path.is_file(), f"missing CPA top-level manifest: {top_manifest_path}")
    require(checksums_path.is_file(), f"missing CPA checksums.txt: {checksums_path}")

    top_manifest_bytes = top_manifest_path.read_bytes()
    actual_manifest_sha256 = sha256_hex(top_manifest_bytes)
    require(
        actual_manifest_sha256 == expected_manifest_sha256,
        f"cpa-custom-archives-manifest.json sha256 mismatch: got {actual_manifest_sha256}, want {expected_manifest_sha256}",
    )

    top = json.loads(top_manifest_bytes.decode("utf-8"))
    require(type(top) is dict, "cpa-custom-archives-manifest.json must be a JSON object")
    require(top.get("schema_version") == SCHEMA_VERSION, f"unsupported CPA manifest schema_version: {top.get('schema_version')!r}")
    require(top.get("source_type") == CPA_SOURCE_TYPE, f"invalid CPA manifest source_type: {top.get('source_type')!r}")

    top_repo = image_evidence.validate_custom_cpa_repo(top.get("source_repo", ""))
    require(
        top_repo == expected_source_repo,
        f"source_repo mismatch: manifest={top_repo!r}, expected={expected_source_repo!r}",
    )
    top_commit = validate_commit(top.get("source_commit", ""), "manifest.source_commit")
    require(
        top_commit == expected_source_commit,
        f"source_commit mismatch: manifest={top_commit}, expected={expected_source_commit}",
    )
    top_upstream_base = validate_commit(top.get("upstream_base_commit", ""), "manifest.upstream_base_commit")
    top_version = validate_version(top.get("version", ""), "manifest.version")
    require(
        top_version == expected_version,
        f"version mismatch: manifest={top_version!r}, expected={expected_version!r}",
    )
    top_build_date = validate_build_date(top.get("build_date", ""), "manifest.build_date")

    top_abi, top_expected_cgo = validate_abi_profile(top.get("abi_profile", ""), "manifest.abi_profile")
    require(
        top_abi == expected_abi_profile,
        f"abi_profile mismatch: manifest={top_abi!r}, expected={expected_abi_profile!r}",
    )
    require(
        isinstance(top.get("cgo_enabled"), bool) and top["cgo_enabled"] is expected_cgo and top["cgo_enabled"] is top_expected_cgo,
        f"cgo_enabled mismatch for abi_profile={expected_abi_profile!r}: manifest={top.get('cgo_enabled')!r}, want {expected_cgo!r}",
    )

    top_caps = top.get("required_capabilities")
    require(
        isinstance(top_caps, list)
        and all(isinstance(item, str) and item.strip() != "" for item in top_caps)
        and set(REQUIRED_CAPABILITIES) <= set(top_caps),
        f"manifest missing baseline required_capabilities: got {top_caps!r}",
    )
    top_license_sha = validate_hex_sha256(top.get("license_sha256", ""), "manifest.license_sha256")
    require(
        top_license_sha == expected_license_sha256,
        f"license_sha256 mismatch: manifest={top_license_sha}, expected={expected_license_sha256}",
    )
    if "checksums_file" in top:
        require(top["checksums_file"] == "checksums.txt", f"unexpected checksums_file: {top['checksums_file']!r}")

    checksums_bytes = checksums_path.read_bytes()
    actual_checksums_sha = sha256_hex(checksums_bytes)
    require(
        top.get("checksums_sha256") == actual_checksums_sha,
        f"checksums.txt sha256 mismatch: actual={actual_checksums_sha}, manifest={top.get('checksums_sha256')!r}",
    )
    parsed_checksums: dict[str, str] = {}
    checksum_lines = checksums_bytes.decode("utf-8").splitlines()
    require(len(checksum_lines) > 0, "checksums.txt must not be empty")
    for line in checksum_lines:
        require(line.strip() != "", "checksums.txt must not contain blank lines")
        parts = line.split("  ", 1)
        require(len(parts) == 2, f"malformed checksums.txt line: {line!r}")
        digest_hex, fname = parts
        validate_hex_sha256(digest_hex, f"checksums.txt[{fname}]")
        require(fname not in parsed_checksums, f"duplicate entry in checksums.txt: {fname!r}")
        parsed_checksums[fname] = digest_hex

    top_platforms = top.get("platforms")
    require(
        type(top_platforms) is dict and set(top_platforms.keys()) == set(PLATFORMS),
        f"manifest platforms must cover exact {PLATFORMS}",
    )

    expected_archive_names = set()
    verified_platforms: dict[str, dict] = {}
    for plat in PLATFORMS:
        spec = PLATFORM_SPECS[plat]
        rec = top_platforms[plat]
        require(type(rec) is dict, f"invalid manifest platform record for {plat}")

        expected_arc_name = cpa_archive_filename(expected_version, plat)
        expected_archive_names.add(expected_arc_name)
        require(
            rec.get("archive_name") == expected_arc_name,
            f"archive_name mismatch for {plat}: manifest={rec.get('archive_name')!r}, expected={expected_arc_name!r}",
        )
        require(
            rec.get("goos") == spec["goos"] and rec.get("goarch") == spec["goarch"],
            f"goos/goarch mismatch for {plat}: got ({rec.get('goos')!r}, {rec.get('goarch')!r})",
        )
        require(
            rec.get("asset_arch") == spec["asset_arch"],
            f"asset_arch mismatch for {plat}: manifest={rec.get('asset_arch')!r}, expected={spec['asset_arch']!r}",
        )
        if "archive_format" in rec:
            require(rec["archive_format"] == "tar.gz", f"unexpected archive_format for {plat}: {rec['archive_format']!r}")
        if "executable_name" in rec:
            require(rec["executable_name"] == "cli-proxy-api", f"unexpected executable_name for {plat}: {rec['executable_name']!r}")

        arc_path = cpa_dir / expected_arc_name
        require(arc_path.is_file(), f"missing CPA archive for {plat}: {arc_path}")
        arc_bytes = arc_path.read_bytes()
        actual_arc_sha = sha256_hex(arc_bytes)
        require(
            actual_arc_sha == expected_archive_sha256[plat],
            f"archive_sha256 mismatch for {plat}: actual={actual_arc_sha}, expected={expected_archive_sha256[plat]}",
        )
        require(
            rec.get("archive_sha256") == actual_arc_sha,
            f"manifest archive_sha256 mismatch for {plat}: manifest={rec.get('archive_sha256')!r}, actual={actual_arc_sha}",
        )
        require(
            parsed_checksums.get(expected_arc_name) == actual_arc_sha,
            f"checksums.txt digest mismatch for {expected_arc_name}",
        )
        if "archive_size" in rec:
            require(
                rec["archive_size"] == len(arc_bytes),
                f"archive_size mismatch for {plat}: manifest={rec['archive_size']!r}, actual={len(arc_bytes)}",
            )

        entries, modes = _read_safe_targz_entries(arc_path)
        require(
            set(entries.keys()) == {"cli-proxy-api", "LICENSE", "cpa-custom-manifest.json"},
            f"unexpected archive members for {plat}: {sorted(entries.keys())}",
        )
        require(
            (modes["cli-proxy-api"] & 0o111) != 0 and (modes["cli-proxy-api"] & 0o6000) == 0,
            f"cli-proxy-api mode is not safely executable for {plat}: {oct(modes['cli-proxy-api'])}",
        )

        bin_bytes = entries["cli-proxy-api"]
        _check_elf64(
            bin_bytes,
            plat,
            f"{expected_arc_name}:cli-proxy-api",
            require_static=(expected_abi_profile == "static-no-plugin"),
        )
        actual_exe_sha = sha256_hex(bin_bytes)
        require(
            actual_exe_sha == expected_executable_sha256[plat],
            f"executable_sha256 mismatch for {plat}: actual={actual_exe_sha}, expected={expected_executable_sha256[plat]}",
        )
        require(
            rec.get("executable_sha256") == actual_exe_sha,
            f"manifest executable_sha256 mismatch for {plat}: manifest={rec.get('executable_sha256')!r}, actual={actual_exe_sha}",
        )
        require(
            rec.get("artifact_id") == f"sha256:{actual_exe_sha}",
            f"manifest artifact_id mismatch for {plat}: manifest={rec.get('artifact_id')!r}",
        )

        lic_bytes = entries["LICENSE"]
        require(len(lic_bytes) > 0, f"LICENSE in {expected_arc_name} must not be empty")
        actual_lic_sha = sha256_hex(lic_bytes)
        require(
            actual_lic_sha == expected_license_sha256,
            f"LICENSE sha256 mismatch in {expected_arc_name}: actual={actual_lic_sha}, expected={expected_license_sha256}",
        )
        require(
            rec.get("license_sha256") == actual_lic_sha,
            f"manifest platform license_sha256 mismatch for {plat}",
        )

        per_manifest_bytes = entries["cpa-custom-manifest.json"]
        actual_per_manifest_sha = sha256_hex(per_manifest_bytes)
        require(
            rec.get("manifest_sha256") == actual_per_manifest_sha,
            f"per-arch manifest_sha256 mismatch for {plat}: manifest={rec.get('manifest_sha256')!r}, actual={actual_per_manifest_sha}",
        )
        per_manifest = json.loads(per_manifest_bytes.decode("utf-8"))
        require(type(per_manifest) is dict, f"per-arch cpa-custom-manifest.json must be JSON object for {plat}")
        require(per_manifest.get("schema_version") == SCHEMA_VERSION, f"per-arch schema_version mismatch for {plat}")
        require(per_manifest.get("source_type") == CPA_SOURCE_TYPE, f"per-arch source_type mismatch for {plat}")
        require(per_manifest.get("source_repo") == expected_source_repo, f"per-arch source_repo mismatch for {plat}")
        require(per_manifest.get("source_commit") == expected_source_commit, f"per-arch source_commit mismatch for {plat}")
        require(per_manifest.get("upstream_base_commit") == top_upstream_base, f"per-arch upstream_base_commit mismatch for {plat}")
        require(per_manifest.get("version") == expected_version, f"per-arch version mismatch for {plat}")
        require(per_manifest.get("build_date") == top_build_date, f"per-arch build_date mismatch for {plat}")
        require(per_manifest.get("platform") == plat, f"per-arch platform mismatch for {plat}")
        require(
            per_manifest.get("goos") == spec["goos"]
            and per_manifest.get("goarch") == spec["goarch"]
            and per_manifest.get("asset_arch") == spec["asset_arch"],
            f"per-arch goos/goarch/asset_arch mismatch for {plat}",
        )
        per_abi, per_expected_cgo = validate_abi_profile(per_manifest.get("abi_profile", ""), f"per-arch[{plat}].abi_profile")
        require(
            per_abi == expected_abi_profile,
            f"per-arch abi_profile mismatch for {plat}: archive={per_abi!r}, expected={expected_abi_profile!r}",
        )
        require(
            isinstance(per_manifest.get("cgo_enabled"), bool)
            and per_manifest["cgo_enabled"] is expected_cgo
            and per_manifest["cgo_enabled"] is per_expected_cgo,
            f"per-arch cgo_enabled mismatch for {plat}: archive={per_manifest.get('cgo_enabled')!r}, want {expected_cgo!r}",
        )
        require(per_manifest.get("executable_name") == "cli-proxy-api", f"per-arch executable_name mismatch for {plat}")
        require(per_manifest.get("executable_sha256") == actual_exe_sha, f"per-arch executable_sha256 mismatch for {plat}")
        require(per_manifest.get("artifact_id") == f"sha256:{actual_exe_sha}", f"per-arch artifact_id mismatch for {plat}")
        require(per_manifest.get("license_sha256") == actual_lic_sha, f"per-arch license_sha256 mismatch for {plat}")
        require(
            per_manifest.get("required_capabilities") == top_caps,
            f"per-arch required_capabilities mismatch for {plat}",
        )

        verified_platforms[plat] = {
            "archiveName": expected_arc_name,
            "archiveSha256": actual_arc_sha,
            "archiveSize": len(arc_bytes),
            "executableSha256": actual_exe_sha,
            "artifactId": f"sha256:{actual_exe_sha}",
            "licenseSha256": actual_lic_sha,
            "perArchiveManifestSha256": actual_per_manifest_sha,
        }

    require(
        set(parsed_checksums.keys()) == expected_archive_names,
        f"checksums.txt entries differ from expected dual-arch archives: {sorted(parsed_checksums.keys())}",
    )

    return {
        "schemaVersion": SCHEMA_VERSION,
        "verified": True,
        "manifestSha256": actual_manifest_sha256,
        "sourceType": CPA_SOURCE_TYPE,
        "sourceRepo": expected_source_repo,
        "sourceCommit": expected_source_commit,
        "upstreamBaseCommit": top_upstream_base,
        "version": expected_version,
        "buildDate": top_build_date,
        "abiProfile": expected_abi_profile,
        "cgoEnabled": expected_cgo,
        "checksumsSha256": actual_checksums_sha,
        "licenseSha256": expected_license_sha256,
        "requiredCapabilities": list(REQUIRED_CAPABILITIES),
        "platforms": verified_platforms,
    }


def validate_version(version: str, label: str = "version") -> str:
    require(
        isinstance(version, str) and VERSION_RE.fullmatch(version) is not None,
        f"invalid {label}: {version!r}",
    )
    require(
        version.lower() not in ("latest", "unknown"),
        f"{label} must not be latest or unknown: {version!r}",
    )
    return version


def validate_commit(commit: str, label: str) -> str:
    require(
        isinstance(commit, str) and COMMIT_RE.fullmatch(commit) is not None,
        f"{label} must be a 40-hex commit SHA, got {commit!r}",
    )
    return commit


def parse_custom_pinned_image_ref(image_ref: str) -> tuple[str, str, str]:
    require(isinstance(image_ref, str) and image_ref.strip() != "", "missing custom image reference")
    require(not re.search(r"(^|:)latest($|@)", image_ref, re.I), f"custom image ref must not use :latest ({image_ref})")
    match = PINNED_IMAGE_REF_RE.fullmatch(image_ref)
    require(match is not None, f"custom image ref must pin <repo>:<tag>@sha256:<digest>: {image_ref}")
    repo, tag, digest_val = match.groups()
    validate_version(tag, "image tag")
    require(
        repo.lower() not in OFFICIAL_CPAMP_IMAGE_REPOS,
        f"custom bundle image must use an independent repository, not official {repo}",
    )
    return repo, tag, digest_val


def build_input_lock(
    *,
    cpamp_repo: str,
    cpamp_commit: str,
    cpamp_version: str,
    cpa_archives_manifest: dict,
    cpamp_upstream_base: str = DEFAULT_CPAMP_UPSTREAM_BASE,
    cpa_upstream_base: str | None = None,
    expected_abi_profile: str | None = None,
    cpa_manifest_sha256: str | None = None,
) -> dict:
    """Build Layer 1 (pre-build input lock) from CPA's cpa-custom-archives-manifest.json."""
    require(type(cpa_archives_manifest) is dict, "cpa_archives_manifest must be a JSON object")
    require(cpa_archives_manifest.get("source_type") == CPA_SOURCE_TYPE, "CPA manifest must have source_type=custom-pinned")
    cpa_repo = image_evidence.validate_custom_cpa_repo(cpa_archives_manifest.get("source_repo", ""))
    cpa_commit = validate_commit(cpa_archives_manifest.get("source_commit", ""), "cpa.source_commit")
    cpa_base = validate_commit(
        cpa_upstream_base or cpa_archives_manifest.get("upstream_base_commit", DEFAULT_CPA_UPSTREAM_BASE),
        "cpa.upstream_base_commit",
    )
    cpa_version = validate_version(cpa_archives_manifest.get("version", ""), "cpa.version")
    abi_profile, expected_cgo = validate_abi_profile(cpa_archives_manifest.get("abi_profile", ""), "cpa.abi_profile")
    if expected_abi_profile is not None:
        want_abi, _ = validate_abi_profile(expected_abi_profile, "expected_abi_profile")
        require(
            abi_profile == want_abi,
            f"cpa abi_profile mismatch before lock generation: manifest={abi_profile!r}, expected={want_abi!r}",
        )
    if "cgo_enabled" in cpa_archives_manifest:
        require(
            isinstance(cpa_archives_manifest["cgo_enabled"], bool)
            and cpa_archives_manifest["cgo_enabled"] is expected_cgo,
            f"cpa cgo_enabled mismatch for abi_profile={abi_profile!r}: got {cpa_archives_manifest['cgo_enabled']!r}",
        )
    if cpa_manifest_sha256 is not None:
        cpa_manifest_sha256 = validate_hex_sha256(cpa_manifest_sha256, "cpa_manifest_sha256")
    cpamp_commit = validate_commit(cpamp_commit, "cpamp.source_commit")
    cpamp_upstream_base = validate_commit(cpamp_upstream_base, "cpamp.upstream_base_commit")
    cpamp_version = validate_version(cpamp_version, "cpamp.version")
    require(
        isinstance(cpamp_repo, str) and image_evidence.GITHUB_REPO_RE.fullmatch(cpamp_repo) is not None,
        f"invalid cpamp repository URL: {cpamp_repo!r}",
    )

    cpa_caps = cpa_archives_manifest.get("required_capabilities")
    require(
        isinstance(cpa_caps, list) and set(REQUIRED_CAPABILITIES) <= set(cpa_caps),
        "CPA manifest missing required capabilities",
    )
    cpa_platforms_in = cpa_archives_manifest.get("platforms")
    require(
        type(cpa_platforms_in) is dict and set(cpa_platforms_in.keys()) == set(PLATFORMS),
        "CPA manifest must cover exact linux/amd64 and linux/arm64",
    )
    cpa_platforms = {}
    for plat in PLATFORMS:
        rec = cpa_platforms_in[plat]
        require(type(rec) is dict, f"invalid CPA platform record for {plat}")
        exe_sha = rec.get("executable_sha256", "")
        arc_sha = rec.get("archive_sha256", "")
        lic_sha = rec.get("license_sha256", cpa_archives_manifest.get("license_sha256", ""))
        require(HEX_SHA_RE.fullmatch(exe_sha) is not None, f"invalid executable_sha256 for {plat}")
        require(HEX_SHA_RE.fullmatch(arc_sha) is not None, f"invalid archive_sha256 for {plat}")
        require(HEX_SHA_RE.fullmatch(lic_sha) is not None, f"invalid license_sha256 for {plat}")
        cpa_platforms[plat] = {
            "archiveName": rec.get("archive_name", ""),
            "archiveSha256": arc_sha,
            "executableSha256": exe_sha,
            "artifactId": f"sha256:{exe_sha}",
            "licenseSha256": lic_sha,
        }
        require(bool(cpa_platforms[plat]["archiveName"]), f"missing archiveName for {plat}")

    cpa_section = {
        "sourceType": CPA_SOURCE_TYPE,
        "repository": cpa_repo,
        "sourceCommit": cpa_commit,
        "upstreamBaseCommit": cpa_base,
        "version": cpa_version,
        "abiProfile": abi_profile,
        "checksumsSha256": cpa_archives_manifest.get("checksums_sha256", ""),
        "licenseSha256": cpa_archives_manifest.get("license_sha256", ""),
        "requiredCapabilities": list(REQUIRED_CAPABILITIES),
        "platforms": cpa_platforms,
    }
    if cpa_manifest_sha256 is not None:
        cpa_section["manifestSha256"] = cpa_manifest_sha256

    lock = {
        "schemaVersion": SCHEMA_VERSION,
        "layer": LAYER_INPUT_LOCK,
        "bundleFlavor": BUNDLE_FLAVOR,
        "cpaSourceType": CPA_SOURCE_TYPE,
        "cpamp": {
            "repository": cpamp_repo,
            "sourceCommit": cpamp_commit,
            "upstreamBaseCommit": cpamp_upstream_base,
            "version": cpamp_version,
            "sqliteExtMigrationVersion": SQLITE_EXT_MIGRATION_VERSION,
        },
        "cpa": cpa_section,
        "buildPolicy": {
            "dockerfileTarget": BUNDLE_FLAVOR,
            "platforms": list(PLATFORMS),
            "defaultWriteMode": "observe",
            "allowUnpinnedLocalCpa": False,
            "allowOfficialHotUpdate": False,
        },
    }
    validate_input_lock(lock)
    return lock


def validate_input_lock(lock: dict) -> dict:
    require(type(lock) is dict, "input lock must be a JSON object")
    require(lock.get("schemaVersion") == SCHEMA_VERSION, "invalid input lock schemaVersion")
    require(lock.get("layer") == LAYER_INPUT_LOCK, "invalid input lock layer")
    require(lock.get("bundleFlavor") == BUNDLE_FLAVOR, "input lock bundleFlavor must be full-custom")
    require(lock.get("cpaSourceType") == CPA_SOURCE_TYPE, "input lock cpaSourceType must be custom-pinned")

    cpamp = lock.get("cpamp")
    require(type(cpamp) is dict, "input lock missing cpamp section")
    require(
        isinstance(cpamp.get("repository"), str) and image_evidence.GITHUB_REPO_RE.fullmatch(cpamp["repository"]) is not None,
        "invalid cpamp.repository",
    )
    validate_commit(cpamp.get("sourceCommit", ""), "cpamp.sourceCommit")
    validate_commit(cpamp.get("upstreamBaseCommit", ""), "cpamp.upstreamBaseCommit")
    validate_version(cpamp.get("version", ""), "cpamp.version")
    require(cpamp.get("sqliteExtMigrationVersion") == SQLITE_EXT_MIGRATION_VERSION,
            "cpamp.sqliteExtMigrationVersion must be 3")

    cpa = lock.get("cpa")
    require(type(cpa) is dict, "input lock missing cpa section")
    validate_commit(cpa.get("upstreamBaseCommit", ""), "cpa.upstreamBaseCommit")
    validate_abi_profile(cpa.get("abiProfile", ""), "cpa.abiProfile")
    require(HEX_SHA_RE.fullmatch(cpa.get("checksumsSha256", "")) is not None, "invalid cpa.checksumsSha256")
    if "manifestSha256" in cpa and cpa["manifestSha256"] is not None:
        validate_hex_sha256(cpa["manifestSha256"], "cpa.manifestSha256")
    image_evidence.normalize_custom_cpa_allowlist(lock)

    policy = lock.get("buildPolicy")
    require(type(policy) is dict, "input lock missing buildPolicy")
    require(policy.get("dockerfileTarget") == BUNDLE_FLAVOR, "buildPolicy.dockerfileTarget must be full-custom")
    require(policy.get("platforms") == list(PLATFORMS), "buildPolicy.platforms must be linux/amd64 and linux/arm64")
    require(policy.get("defaultWriteMode") == "observe", "buildPolicy.defaultWriteMode must be observe")
    require(policy.get("allowUnpinnedLocalCpa") is False, "buildPolicy.allowUnpinnedLocalCpa must be false")
    require(policy.get("allowOfficialHotUpdate") is False, "buildPolicy.allowOfficialHotUpdate must be false")
    return lock


def render_custom_compose(image_ref: str) -> str:
    """Render a digest-pinned docker-compose.custom.yml for full-custom deployment."""
    parse_custom_pinned_image_ref(image_ref)
    return (
        "# Paired custom full-custom bundle Compose overlay (digest-pinned, never :latest).\n"
        "# Default docker-compose.yml remains bound to official CPAMP images.\n"
        "services:\n"
        "  cpamp:\n"
        f"    image: '{image_ref}'\n"
        "    restart: unless-stopped\n"
        "    stop_grace_period: 150s\n"
        "    ports:\n"
        "      - '${CPAMP_PUBLIC_PORT:-18317}:18317'\n"
        "    environment:\n"
        "      CPAMP_BUNDLE_FLAVOR: 'full-custom'\n"
        "      CPAMP_EXT_WRITE_MODE: '${CPAMP_EXT_WRITE_MODE:-observe}'\n"
        "      CPAMP_EXT_ENABLED_ACTIONS: '${CPAMP_EXT_ENABLED_ACTIONS:-}'\n"
        "      CPAMP_PUBLIC_ORIGIN: '${CPAMP_PUBLIC_ORIGIN:-}'\n"
        "      CPAMP_DRAIN_TIMEOUT: '${CPAMP_DRAIN_TIMEOUT:-90s}'\n"
        "      USAGE_COLLECTOR_MODE: 'auto'\n"
        "      USAGE_RESP_QUEUE: 'usage'\n"
        "      USAGE_RESP_POP_SIDE: 'right'\n"
        "      USAGE_BATCH_SIZE: '100'\n"
        "      USAGE_POLL_INTERVAL_MS: '500'\n"
        "      USAGE_QUERY_LIMIT: '50000'\n"
        "      USAGE_CORS_ORIGINS: '*'\n"
        "    volumes:\n"
        "      - cpamp-custom-data:/data\n"
        "    healthcheck:\n"
        "      test: ['CMD', 'wget', '-qO-', 'http://127.0.0.1:18317/health']\n"
        "      interval: 10s\n"
        "      timeout: 3s\n"
        "      retries: 3\n"
        "\n"
        "volumes:\n"
        "  cpamp-custom-data:\n"
    )


def validate_custom_compose_text(compose_text: str, *, expected_image_ref: str | None = None, allow_env_placeholder: bool = False) -> None:
    """Fail-closed static validation of docker-compose.custom.yml."""
    require(isinstance(compose_text, str) and compose_text.strip() != "", "compose file is empty")
    require("CPAMP_BUNDLE_FLAVOR: 'full-custom'" in compose_text, "compose missing CPAMP_BUNDLE_FLAVOR=full-custom")
    require(
        "CPAMP_EXT_WRITE_MODE: '${CPAMP_EXT_WRITE_MODE:-observe}'" in compose_text,
        "compose must default CPAMP_EXT_WRITE_MODE to observe",
    )
    require(
        "CPAMP_EXT_ENABLED_ACTIONS: '${CPAMP_EXT_ENABLED_ACTIONS:-}'" in compose_text,
        "compose must default CPAMP_EXT_ENABLED_ACTIONS to empty",
    )
    require("target: full\n" not in compose_text and "target: full\r\n" not in compose_text,
            "custom compose must never build official target: full")
    require("seakee/cpamp:latest" not in compose_text, "custom compose must never reference official seakee/cpamp:latest")

    image_match = re.search(r"(?m)^\s*image:\s*['\"]?([^'\"\r\n]+)['\"]?\s*$", compose_text)
    require(image_match is not None, "compose missing services.cpamp.image")
    image_val = image_match.group(1).strip()

    if allow_env_placeholder and image_val.startswith("${CPAMP_CUSTOM_IMAGE:?"):
        require("sha256" in image_val, "placeholder CPAMP_CUSTOM_IMAGE guidance must require @sha256 digest")
        return

    parse_custom_pinned_image_ref(image_val)
    if expected_image_ref is not None:
        require(image_val == expected_image_ref, f"compose image {image_val!r} differs from expected {expected_image_ref!r}")


def validate_compatibility_report(
    report: dict,
    *,
    expected_image_ref: str | None = None,
    expected_manifest_digest: str | None = None,
) -> dict:
    """Validate a compatibility test report before binding it into a Layer 2 receipt."""
    require(type(report) is dict, "compatibility report must be a JSON object")
    require(
        report.get("status") == "passed",
        f"compatibility report status must be 'passed', got {report.get('status')!r}",
    )
    if expected_image_ref is not None and "imageRef" in report:
        require(
            report["imageRef"] == expected_image_ref,
            f"compatibility report imageRef {report['imageRef']!r} differs from expected {expected_image_ref!r}",
        )
    if expected_manifest_digest is not None and "manifestDigest" in report:
        require(
            report["manifestDigest"] == expected_manifest_digest,
            f"compatibility report manifestDigest {report['manifestDigest']!r} differs from expected {expected_manifest_digest!r}",
        )
    checks = report.get("checks")
    if checks is not None:
        if type(checks) is dict:
            require(len(checks) > 0, "compatibility report checks map must not be empty")
            for name, entry in checks.items():
                if type(entry) is dict:
                    if "passed" in entry:
                        require(entry["passed"] is True, f"compatibility check {name!r} did not pass")
                    if "status" in entry:
                        allowed = ("passed", "not_applicable") if entry.get("optional") is True else ("passed",)
                        require(
                            entry["status"] in allowed,
                            f"compatibility check {name!r} has invalid status {entry['status']!r}",
                        )
        elif isinstance(checks, list):
            require(len(checks) > 0, "compatibility report checks list must not be empty")
            for idx, entry in enumerate(checks):
                require(type(entry) is dict, f"compatibility check[{idx}] must be an object")
                if "passed" in entry:
                    require(entry["passed"] is True, f"compatibility check[{idx}] did not pass")
                if "status" in entry:
                    allowed = ("passed", "not_applicable") if entry.get("optional") is True else ("passed",)
                    require(
                        entry["status"] in allowed,
                        f"compatibility check[{idx}] has invalid status {entry['status']!r}",
                    )
        else:
            raise ValueError("compatibility report checks must be an object or list")
    return report


def verify_remote_index(
    *,
    oci_summary: dict,
    remote_index_raw: bytes,
    image_repository: str,
    image_tag: str,
    platform_manifests_raw: dict[str, bytes] | None = None,
) -> dict:
    """Verify remote multi-arch index and dual-platform manifests match local OCI summary."""
    require(type(oci_summary) is dict, "oci_summary must be a JSON object")
    expected_index_digest = oci_summary.get("manifestDigest", "")
    require(SHA_RE.fullmatch(expected_index_digest) is not None, "invalid oci_summary manifestDigest")
    image_ref = f"{image_repository}:{image_tag}@{expected_index_digest}"
    repo, tag, digest_val = parse_custom_pinned_image_ref(image_ref)

    require(isinstance(remote_index_raw, (bytes, bytearray)) and len(remote_index_raw) > 0, "empty remote index manifest")
    actual_index_digest = sha256_digest(bytes(remote_index_raw))
    require(
        actual_index_digest == digest_val,
        f"remote multi-arch index digest mismatch: remote={actual_index_digest}, local={digest_val}",
    )

    remote_index = json.loads(bytes(remote_index_raw).decode("utf-8"))
    require(type(remote_index) is dict, "remote index must be a JSON object")
    media_type = remote_index.get("mediaType")
    if media_type is not None:
        require(
            media_type in (INDEX_TYPE, DOCKER_INDEX_TYPE),
            f"unexpected remote index mediaType: {media_type!r}",
        )
    descs = remote_index.get("manifests")
    require(isinstance(descs, list) and len(descs) >= len(PLATFORMS), "remote index missing platform manifests")

    remote_by_plat: dict[str, dict] = {}
    for desc in descs:
        require(type(desc) is dict, "invalid descriptor in remote index")
        plat_obj = desc.get("platform") or {}
        os_name = plat_obj.get("os")
        arch_name = plat_obj.get("architecture")
        if os_name == "unknown" and arch_name == "unknown":
            continue
        key = f"{os_name}/{arch_name}"
        require(key in PLATFORM_ARCH and key not in remote_by_plat, f"unexpected/duplicate remote platform: {key!r}")
        remote_by_plat[key] = desc
    require(set(remote_by_plat.keys()) == set(PLATFORMS), f"remote index must contain exact {PLATFORMS}")

    summary_plats = oci_summary.get("platforms")
    require(
        type(summary_plats) is dict and set(summary_plats.keys()) == set(PLATFORMS),
        "oci_summary missing linux/amd64 and linux/arm64 platforms",
    )

    verified_platforms: dict[str, dict] = {}
    for plat in PLATFORMS:
        expected_plat_digest = summary_plats[plat].get("manifestDigest", "")
        expected_cfg_digest = summary_plats[plat].get("imageConfigDigest", "")
        require(SHA_RE.fullmatch(expected_plat_digest) is not None, f"invalid oci_summary manifestDigest for {plat}")
        require(SHA_RE.fullmatch(expected_cfg_digest) is not None, f"invalid oci_summary imageConfigDigest for {plat}")
        actual_plat_digest = remote_by_plat[plat].get("digest", "")
        require(
            actual_plat_digest == expected_plat_digest,
            f"remote {plat} manifest digest mismatch: remote={actual_plat_digest!r}, local={expected_plat_digest}",
        )
        plat_record = {
            "manifestDigest": actual_plat_digest,
            "imageConfigDigest": expected_cfg_digest,
            "platformManifestVerified": False,
        }
        if platform_manifests_raw is not None and plat in platform_manifests_raw:
            raw_plat = bytes(platform_manifests_raw[plat])
            require(len(raw_plat) > 0, f"empty remote platform manifest for {plat}")
            require(
                sha256_digest(raw_plat) == expected_plat_digest,
                f"remote {plat} raw manifest bytes digest mismatch",
            )
            plat_manifest = json.loads(raw_plat.decode("utf-8"))
            require(type(plat_manifest) is dict, f"remote {plat} manifest must be a JSON object")
            plat_media = plat_manifest.get("mediaType")
            if plat_media is not None:
                require(
                    plat_media in (MANIFEST_TYPE, DOCKER_MANIFEST_TYPE),
                    f"unexpected remote {plat} manifest mediaType: {plat_media!r}",
                )
            cfg_desc = plat_manifest.get("config") or {}
            require(
                cfg_desc.get("digest") == expected_cfg_digest,
                f"remote {plat} image config digest mismatch: remote={cfg_desc.get('digest')!r}, local={expected_cfg_digest}",
            )
            plat_record["platformManifestVerified"] = True
        verified_platforms[plat] = plat_record

    return {
        "schemaVersion": SCHEMA_VERSION,
        "verified": True,
        "repository": repo,
        "tag": tag,
        "imageRef": image_ref,
        "manifestDigest": actual_index_digest,
        "platforms": verified_platforms,
    }


def validate_remote_verification(
    remote_verification: dict,
    *,
    expected_image_ref: str,
    expected_manifest_digest: str,
    expected_platforms: dict,
) -> dict:
    require(type(remote_verification) is dict, "remoteVerification must be a JSON object")
    require(remote_verification.get("verified") is True, "remoteVerification.verified must be true")
    require(
        remote_verification.get("imageRef") == expected_image_ref,
        f"remoteVerification.imageRef {remote_verification.get('imageRef')!r} differs from {expected_image_ref!r}",
    )
    require(
        remote_verification.get("manifestDigest") == expected_manifest_digest,
        f"remoteVerification.manifestDigest {remote_verification.get('manifestDigest')!r} differs from {expected_manifest_digest!r}",
    )
    rem_plats = remote_verification.get("platforms")
    require(
        type(rem_plats) is dict and set(rem_plats.keys()) == set(PLATFORMS),
        "remoteVerification must cover exact linux/amd64 and linux/arm64",
    )
    for plat in PLATFORMS:
        rec = rem_plats[plat]
        require(type(rec) is dict, f"invalid remoteVerification platform record for {plat}")
        require(
            rec.get("manifestDigest") == expected_platforms[plat]["manifestDigest"],
            f"remoteVerification {plat} manifestDigest differs from receipt image",
        )
        require(
            rec.get("imageConfigDigest") == expected_platforms[plat]["imageConfigDigest"],
            f"remoteVerification {plat} imageConfigDigest differs from receipt image",
        )
    return remote_verification


def build_release_receipt(
    *,
    input_lock: dict,
    image_repository: str,
    image_tag: str,
    manifest_digest: str,
    platform_records: dict,
    compose_bytes: bytes,
    compatibility_tests: dict,
    remote_verification: dict | None = None,
    compat_report_sha256: str | None = None,
    previous_image_ref: str | None = None,
    previous_receipt_sha256: str | None = None,
) -> dict:
    """Build Layer 2 (post-build release receipt) referencing Layer 1 digest."""
    validate_input_lock(input_lock)
    lock_sha = sha256_digest(canonical_bytes(input_lock))
    image_ref = f"{image_repository}:{image_tag}@{manifest_digest}"
    repo, tag, digest_val = parse_custom_pinned_image_ref(image_ref)
    validate_custom_compose_text(compose_bytes.decode("utf-8"), expected_image_ref=image_ref)

    require(
        type(platform_records) is dict and set(platform_records.keys()) == set(PLATFORMS),
        "platform_records must contain exact linux/amd64 and linux/arm64",
    )
    platforms_out = {}
    for plat in PLATFORMS:
        rec = platform_records[plat]
        require(type(rec) is dict, f"invalid receipt platform record for {plat}")
        for key in ("manifestDigest", "imageConfigDigest", "provenanceSha256", "cpaArtifactId"):
            require(SHA_RE.fullmatch(rec.get(key, "")) is not None, f"invalid {key} for {plat}")
        expected_cpa_id = input_lock["cpa"]["platforms"][plat]["artifactId"]
        require(
            rec["cpaArtifactId"] == expected_cpa_id,
            f"receipt cpaArtifactId differs from Layer 1 input lock for {plat}",
        )
        platforms_out[plat] = {
            "manifestDigest": rec["manifestDigest"],
            "imageConfigDigest": rec["imageConfigDigest"],
            "provenanceSha256": rec["provenanceSha256"],
            "cpaArtifactId": rec["cpaArtifactId"],
        }

    validate_compatibility_report(
        compatibility_tests,
        expected_image_ref=image_ref,
        expected_manifest_digest=digest_val,
    )
    if compat_report_sha256 is not None:
        require(SHA_RE.fullmatch(compat_report_sha256) is not None, "invalid compatibilityReportSha256")
    if remote_verification is not None:
        validate_remote_verification(
            remote_verification,
            expected_image_ref=image_ref,
            expected_manifest_digest=digest_val,
            expected_platforms=platforms_out,
        )

    rollback: dict[str, str | None] = {
        "previousImageRef": previous_image_ref,
        "previousReceiptSha256": previous_receipt_sha256,
    }
    if previous_image_ref is not None:
        parse_custom_pinned_image_ref(previous_image_ref)
    if previous_receipt_sha256 is not None:
        require(previous_image_ref is not None, "previousReceiptSha256 requires previousImageRef")
        require(SHA_RE.fullmatch(previous_receipt_sha256) is not None, "invalid previousReceiptSha256")

    receipt = {
        "schemaVersion": SCHEMA_VERSION,
        "layer": LAYER_RELEASE_RECEIPT,
        "bundleFlavor": BUNDLE_FLAVOR,
        "cpaSourceType": CPA_SOURCE_TYPE,
        "inputLockSha256": lock_sha,
        "image": {
            "repository": repo,
            "tag": tag,
            "manifestDigest": digest_val,
            "imageRef": image_ref,
            "platforms": platforms_out,
        },
        "compose": {
            "filename": COMPOSE_FILENAME,
            "sha256": sha256_digest(compose_bytes),
        },
        "compatibilityTests": compatibility_tests,
        "rollback": rollback,
    }
    if compat_report_sha256 is not None:
        receipt["compatibilityReportSha256"] = compat_report_sha256
    if remote_verification is not None:
        receipt["remoteVerification"] = remote_verification
    validate_release_receipt(receipt, input_lock, compose_bytes=compose_bytes)
    return receipt


def validate_release_receipt(receipt: dict, input_lock: dict, *, compose_bytes: bytes | None = None) -> dict:
    validate_input_lock(input_lock)
    require(type(receipt) is dict, "release receipt must be a JSON object")
    require(receipt.get("schemaVersion") == SCHEMA_VERSION, "invalid receipt schemaVersion")
    require(receipt.get("layer") == LAYER_RELEASE_RECEIPT, "invalid receipt layer")
    require(receipt.get("bundleFlavor") == BUNDLE_FLAVOR, "receipt bundleFlavor must be full-custom")
    require(receipt.get("cpaSourceType") == CPA_SOURCE_TYPE, "receipt cpaSourceType must be custom-pinned")
    expected_lock_sha = sha256_digest(canonical_bytes(input_lock))
    require(receipt.get("inputLockSha256") == expected_lock_sha, "receipt inputLockSha256 differs from Layer 1 lock")

    img = receipt.get("image")
    require(type(img) is dict, "receipt missing image section")
    repo, tag, digest_val = parse_custom_pinned_image_ref(img.get("imageRef", ""))
    require(img.get("repository") == repo and img.get("tag") == tag and img.get("manifestDigest") == digest_val,
            "receipt image fields inconsistent with imageRef")
    plat_recs = img.get("platforms")
    require(type(plat_recs) is dict and set(plat_recs.keys()) == set(PLATFORMS),
            "receipt must cover linux/amd64 and linux/arm64")
    for plat in PLATFORMS:
        rec = plat_recs[plat]
        require(type(rec) is dict, f"invalid receipt platform {plat}")
        for key in ("manifestDigest", "imageConfigDigest", "provenanceSha256", "cpaArtifactId"):
            require(SHA_RE.fullmatch(rec.get(key, "")) is not None, f"invalid receipt {key} for {plat}")
        require(rec["cpaArtifactId"] == input_lock["cpa"]["platforms"][plat]["artifactId"],
                f"receipt cpaArtifactId differs from input lock for {plat}")

    comp = receipt.get("compose")
    require(type(comp) is dict and comp.get("filename") == COMPOSE_FILENAME and SHA_RE.fullmatch(comp.get("sha256", "")),
            "invalid receipt compose reference")
    if compose_bytes is not None:
        require(sha256_digest(compose_bytes) == comp["sha256"], "compose bytes hash differs from receipt")
        validate_custom_compose_text(compose_bytes.decode("utf-8"), expected_image_ref=img["imageRef"])

    compat = receipt.get("compatibilityTests")
    validate_compatibility_report(
        compat,
        expected_image_ref=img["imageRef"],
        expected_manifest_digest=digest_val,
    )
    if "compatibilityReportSha256" in receipt and receipt["compatibilityReportSha256"] is not None:
        require(SHA_RE.fullmatch(receipt["compatibilityReportSha256"]) is not None, "invalid compatibilityReportSha256")
    if "remoteVerification" in receipt and receipt["remoteVerification"] is not None:
        validate_remote_verification(
            receipt["remoteVerification"],
            expected_image_ref=img["imageRef"],
            expected_manifest_digest=digest_val,
            expected_platforms=plat_recs,
        )
    rollback = receipt.get("rollback")
    require(type(rollback) is dict, "receipt missing rollback section")
    if rollback.get("previousImageRef") is not None:
        parse_custom_pinned_image_ref(rollback["previousImageRef"])
    if rollback.get("previousReceiptSha256") is not None:
        require(rollback.get("previousImageRef") is not None, "previousReceiptSha256 requires previousImageRef")
        require(SHA_RE.fullmatch(rollback["previousReceiptSha256"]) is not None, "invalid previousReceiptSha256")
    return receipt


def _check_elf64(data: bytes, platform: str, name: str, *, require_static: bool = False) -> None:
    expected_machine = ELF_MACHINE[platform]
    require(len(data) >= 64 and data[:7] == b"\x7fELF\x02\x01\x01", f"invalid ELF64 header: {name}")
    elf_type, machine, version = struct.unpack_from("<HHI", data, 16)
    require(elf_type in (2, 3) and machine == expected_machine and version == 1,
            f"binary is not {platform} ELF64: {name}")
    entry, phoff = struct.unpack_from("<QQ", data, 24)
    phentsize, phnum = struct.unpack_from("<HH", data, 54)
    require(
        0 < phnum <= 256 and phentsize >= 56 and phoff >= 64 and phoff + phentsize * phnum <= len(data),
        f"invalid ELF64 program headers: {name}",
    )
    has_exec_entry = False
    for idx in range(phnum):
        offset = phoff + idx * phentsize
        p_type, p_flags = struct.unpack_from("<II", data, offset)
        p_offset, p_vaddr = struct.unpack_from("<QQ", data, offset + 8)
        p_filesz, p_memsz = struct.unpack_from("<QQ", data, offset + 32)
        require(
            p_filesz <= p_memsz and p_offset + p_filesz <= len(data),
            f"invalid ELF64 segment bounds: {name}",
        )
        if require_static and p_type == 3:  # PT_INTERP
            raise ValueError(f"static-no-plugin binary must not contain PT_INTERP dynamic interpreter: {name}")
        if p_type == 1 and (p_flags & 1) and p_filesz > 0 and (p_vaddr <= entry < p_vaddr + p_memsz):
            has_exec_entry = True
    require(has_exec_entry, f"ELF64 binary has no executable PT_LOAD segment covering entry: {name}")


def _read_oci_member(tf: tarfile.TarFile, name: str, limit: int = MAX_BLOB) -> bytes:
    try:
        member = tf.getmember(name)
    except KeyError:
        member = tf.getmember("./" + name)
    require(member.isfile() and member.size <= limit, f"invalid OCI archive member {name}")
    extracted = tf.extractfile(member)
    require(extracted is not None, f"unreadable OCI archive member {name}")
    return extracted.read()


def _read_oci_descriptor(tf: tarfile.TarFile, descriptor: dict, allowed_types: tuple[str, ...]) -> bytes:
    require(type(descriptor) is dict, "missing OCI descriptor")
    require(descriptor.get("mediaType") in allowed_types, f"unexpected OCI mediaType: {descriptor.get('mediaType')!r}")
    digest_val = descriptor.get("digest", "")
    require(SHA_RE.fullmatch(digest_val) is not None, f"invalid OCI digest: {digest_val!r}")
    size = descriptor.get("size")
    require(type(size) is int and 0 < size <= MAX_BLOB, "invalid OCI descriptor size")
    raw = _read_oci_member(tf, "blobs/sha256/" + digest_val[7:])
    require(len(raw) == size and sha256_digest(raw) == digest_val, f"OCI blob mismatch: {digest_val}")
    return raw


def _extract_oci_layer_files(tf: tarfile.TarFile, layers: list[dict], diff_ids: list[str]) -> tuple[dict[str, bytes], dict[str, int]]:
    require(len(layers) == len(diff_ids) and len(layers) > 0, "OCI layer/diff_ids mismatch")
    files: dict[str, bytes] = {}
    modes: dict[str, int] = {}
    wanted_set = set(REQUIRED_CUSTOM_OCI_PATHS)
    for layer_desc, diff_id in zip(layers, diff_ids):
        raw = _read_oci_descriptor(tf, layer_desc, (LAYER_TAR, LAYER_GZIP))
        if layer_desc["mediaType"] == LAYER_GZIP:
            with gzip.GzipFile(fileobj=io.BytesIO(raw)) as gz:
                unpacked = gz.read(MAX_UNCOMPRESSED_LAYER + 1)
        else:
            unpacked = raw
        require(len(unpacked) <= MAX_UNCOMPRESSED_LAYER, "uncompressed layer too large")
        require(sha256_digest(unpacked) == diff_id, "OCI layer diff_id mismatch")
        with tarfile.open(fileobj=io.BytesIO(unpacked), mode="r:") as layer_tar:
            for member in layer_tar:
                require(isinstance(member.name, str) and not member.name.startswith("/"), "unsafe layer path")
                parts = PurePosixPath(member.name).parts
                require(".." not in parts, "unsafe layer traversal")
                while parts and parts[0] == ".":
                    parts = parts[1:]
                canon = "/" + "/".join(parts)
                base = PurePosixPath(canon).name
                parent = str(PurePosixPath(canon).parent)
                if base == ".wh..wh..opq":
                    prefix = parent.rstrip("/") + "/"
                    for k in list(files):
                        if k.startswith(prefix):
                            del files[k]
                            modes.pop(k, None)
                    continue
                if base.startswith(".wh."):
                    target = parent.rstrip("/") + "/" + base[4:]
                    for k in list(files):
                        if k == target or k.startswith(target + "/"):
                            del files[k]
                            modes.pop(k, None)
                    continue
                if canon not in wanted_set and (not canon.startswith(image_evidence.LICENSE_ROOT) or member.isdir()):
                    continue
                require(member.isfile() and member.size <= MAX_FILE, f"missing regular file in image: {canon}")
                extracted = layer_tar.extractfile(member)
                require(extracted is not None, f"unreadable file in image: {canon}")
                files[canon] = extracted.read()
                modes[canon] = member.mode
    missing = sorted(wanted_set - set(files))
    require(not missing, "missing packaged files in full-custom OCI image: " + ", ".join(missing))
    return files, modes


def verify_custom_oci_archive(oci_tar_path: Path, input_lock: dict, *, root_license: bytes, expected_source_inventory: bytes | None = None) -> dict:
    """Inspect a multi-arch full-custom OCI archive against Layer 1 input lock."""
    validate_input_lock(input_lock)
    cpamp_ver = input_lock["cpamp"]["version"]
    cpamp_commit = input_lock["cpamp"]["sourceCommit"]
    cpa_info = input_lock["cpa"]

    with tarfile.open(oci_tar_path, mode="r:*") as tf:
        layout = json.loads(_read_oci_member(tf, "oci-layout", 4096))
        require(layout.get("imageLayoutVersion") == "1.0.0", "not an OCI layout")
        index = json.loads(_read_oci_member(tf, "index.json", 1024 * 1024))
        top_descs = index.get("manifests")
        require(isinstance(top_descs, list) and len(top_descs) == 1, "expected 1 top-level OCI index descriptor")
        top_digest = top_descs[0]["digest"]
        image_index = json.loads(_read_oci_descriptor(tf, top_descs[0], (INDEX_TYPE,)))
        plat_descs = image_index.get("manifests")
        require(isinstance(plat_descs, list) and len(plat_descs) == len(PLATFORMS),
                "OCI index must contain exact linux/amd64 and linux/arm64 manifests")

        by_plat = {}
        for desc in plat_descs:
            plat_obj = desc.get("platform") or {}
            key = f"{plat_obj.get('os')}/{plat_obj.get('architecture')}"
            require(key in PLATFORM_ARCH and key not in by_plat, f"invalid/duplicate OCI platform: {key}")
            by_plat[key] = desc
        require(set(by_plat.keys()) == set(PLATFORMS), "missing required platform manifest in OCI index")

        platform_records = {}
        for plat in PLATFORMS:
            desc = by_plat[plat]
            manifest = json.loads(_read_oci_descriptor(tf, desc, (MANIFEST_TYPE,)))
            config = json.loads(_read_oci_descriptor(tf, manifest["config"], (CONFIG_TYPE,)))
            require(config.get("os") == "linux" and config.get("architecture") == PLATFORM_ARCH[plat],
                    f"image config architecture mismatch for {plat}")
            runtime_cfg = config.get("config") or {}
            labels = runtime_cfg.get("Labels") or {}
            env_list = runtime_cfg.get("Env") or []
            require(labels.get("org.opencontainers.image.revision") == cpamp_commit, f"revision label mismatch for {plat}")
            require(labels.get("org.opencontainers.image.version") == cpamp_ver, f"version label mismatch for {plat}")
            require(labels.get("io.cpamp.bundle.flavor") == BUNDLE_FLAVOR, f"missing full-custom flavor label for {plat}")
            require(labels.get("io.cpamp.cpa.source_type") == CPA_SOURCE_TYPE, f"missing custom-pinned source_type label for {plat}")
            require(labels.get("io.cpamp.cpa.source_commit") == cpa_info["sourceCommit"], f"cpa.source_commit label mismatch for {plat}")
            require("CPAMP_BUNDLE_FLAVOR=full-custom" in env_list, f"missing CPAMP_BUNDLE_FLAVOR=full-custom env for {plat}")
            require("CPAMP_EXT_WRITE_MODE=observe" in env_list, f"missing CPAMP_EXT_WRITE_MODE=observe env for {plat}")

            diff_ids = (config.get("rootfs") or {}).get("diff_ids") or []
            files, modes = _extract_oci_layer_files(tf, manifest.get("layers") or [], diff_ids)
            require(files["/usr/local/share/licenses/cpamp/LICENSE"] == root_license, f"CPAMP LICENSE mismatch for {plat}")
            for path_ in REQUIRED_CUSTOM_OCI_PATHS:
                if path_.startswith("/usr/local/bin/"):
                    require((modes[path_] & 0o111) != 0 and (modes[path_] & 0o6000) == 0,
                            f"non-executable binary in image: {path_}")
                    _check_elf64(
                        files[path_],
                        plat,
                        path_,
                        require_static=(
                            path_ == "/usr/local/bin/cli-proxy-api"
                            and cpa_info.get("abiProfile") == "static-no-plugin"
                        ),
                    )

            inventory = json.loads(files[image_evidence.INVENTORY])
            provenance = json.loads(files[image_evidence.PROVENANCE])
            image_evidence.validate_inventory(
                inventory, "cpamp", files.__getitem__, expected_source=expected_source_inventory, cpa_bundled=True
            )
            image_evidence.validate_provenance(
                provenance, "cpamp", cpamp_ver, cpamp_commit, files.__getitem__,
                cpa_bundled=True, require_base_abi=True,
                cpa_source_type=CPA_SOURCE_TYPE, cpa_allowlist=input_lock,
            )
            require(provenance["platform"] == plat, f"provenance platform mismatch for {plat}")

            cpa_digest = sha256_digest(files["/usr/local/bin/cli-proxy-api"])
            expected_cpa_id = cpa_info["platforms"][plat]["artifactId"]
            require(cpa_digest == expected_cpa_id, f"packaged CPA binary digest mismatch for {plat}")

            platform_records[plat] = {
                "manifestDigest": desc["digest"],
                "imageConfigDigest": manifest["config"]["digest"],
                "provenanceSha256": sha256_digest(files[image_evidence.PROVENANCE]),
                "cpaArtifactId": cpa_digest,
            }

    return {
        "manifestDigest": top_digest,
        "platforms": platform_records,
    }


def _optional_nonempty(value: str | None) -> str | None:
    if value is None:
        return None
    trimmed = value.strip()
    return trimmed if trimmed else None


def main() -> int:
    repo_root = Path(__file__).resolve().parents[2]
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_verify_cpa = sub.add_parser("verify-cpa-inputs")
    p_verify_cpa.add_argument("--cpa-dir", type=Path, required=True)
    p_verify_cpa.add_argument("--expected-manifest-sha256", required=True)
    p_verify_cpa.add_argument("--expected-source-repo", required=True)
    p_verify_cpa.add_argument("--expected-source-commit", required=True)
    p_verify_cpa.add_argument("--expected-version", required=True)
    p_verify_cpa.add_argument("--expected-abi-profile", required=True)
    p_verify_cpa.add_argument("--expected-archive-sha256-amd64", required=True)
    p_verify_cpa.add_argument("--expected-archive-sha256-arm64", required=True)
    p_verify_cpa.add_argument("--expected-executable-sha256-amd64", required=True)
    p_verify_cpa.add_argument("--expected-executable-sha256-arm64", required=True)
    p_verify_cpa.add_argument("--expected-license-sha256", required=True)
    p_verify_cpa.add_argument("--out", type=Path)

    p_lock = sub.add_parser("build-input-lock", aliases=["lock-inputs"])
    p_lock.add_argument("--cpa-manifest", type=Path, required=True)
    p_lock.add_argument("--expected-manifest-sha256")
    p_lock.add_argument("--expected-abi-profile")
    p_lock.add_argument("--cpamp-repo", required=True)
    p_lock.add_argument("--cpamp-commit", required=True)
    p_lock.add_argument("--cpamp-version", required=True)
    p_lock.add_argument("--cpamp-upstream-base", default=DEFAULT_CPAMP_UPSTREAM_BASE)
    p_lock.add_argument("--out", type=Path, required=True)

    p_verify_oci = sub.add_parser("verify-oci")
    p_verify_oci.add_argument("--oci", type=Path, required=True)
    p_verify_oci.add_argument("--input-lock", type=Path, required=True)
    p_verify_oci.add_argument("--root-license", type=Path, default=repo_root / "LICENSE")
    p_verify_oci.add_argument("--source-inventory", type=Path, default=repo_root / "bin/release/embedded-third-party-inventory.txt")
    p_verify_oci.add_argument("--out", type=Path)

    p_verify_remote = sub.add_parser("verify-remote-index")
    p_verify_remote.add_argument("--oci-summary", type=Path, required=True)
    p_verify_remote.add_argument("--remote-index-raw", type=Path, required=True)
    p_verify_remote.add_argument("--platform-raw-amd64", type=Path)
    p_verify_remote.add_argument("--platform-raw-arm64", type=Path)
    p_verify_remote.add_argument("--image-repo", required=True)
    p_verify_remote.add_argument("--image-tag", required=True)
    p_verify_remote.add_argument("--out", type=Path)

    p_compose = sub.add_parser("render-compose")
    p_compose.add_argument("--oci-summary", type=Path, required=True)
    p_compose.add_argument("--image-repo", required=True)
    p_compose.add_argument("--image-tag", required=True)
    p_compose.add_argument("--out", type=Path, required=True)

    p_receipt = sub.add_parser("build-receipt")
    p_receipt.add_argument("--input-lock", type=Path, required=True)
    p_receipt.add_argument("--oci-summary", type=Path, required=True)
    p_receipt.add_argument("--compat-report", type=Path, required=True)
    p_receipt.add_argument("--remote-digests", type=Path)
    p_receipt.add_argument("--image-repo", required=True)
    p_receipt.add_argument("--image-tag", required=True)
    p_receipt.add_argument("--compose-out", type=Path, required=True)
    p_receipt.add_argument("--receipt-out", type=Path, required=True)
    p_receipt.add_argument("--previous-image-ref")
    p_receipt.add_argument("--previous-receipt-sha256")

    args = parser.parse_args()
    try:
        if args.cmd == "verify-cpa-inputs":
            verified = verify_cpa_inputs(
                cpa_dir=args.cpa_dir,
                expected_manifest_sha256=args.expected_manifest_sha256,
                expected_source_repo=args.expected_source_repo,
                expected_source_commit=args.expected_source_commit,
                expected_version=args.expected_version,
                expected_abi_profile=args.expected_abi_profile,
                expected_archive_sha256={
                    "linux/amd64": args.expected_archive_sha256_amd64,
                    "linux/arm64": args.expected_archive_sha256_arm64,
                },
                expected_executable_sha256={
                    "linux/amd64": args.expected_executable_sha256_amd64,
                    "linux/arm64": args.expected_executable_sha256_arm64,
                },
                expected_license_sha256=args.expected_license_sha256,
            )
            if args.out is not None:
                args.out.parent.mkdir(parents=True, exist_ok=True)
                args.out.write_bytes(canonical_bytes(verified))
            print(json.dumps(verified, indent=2, sort_keys=True))
            return 0

        if args.cmd in ("build-input-lock", "lock-inputs"):
            cpa_manifest_bytes = args.cpa_manifest.read_bytes()
            actual_manifest_sha = sha256_hex(cpa_manifest_bytes)
            expected_manifest_sha = _optional_nonempty(args.expected_manifest_sha256)
            if expected_manifest_sha is not None:
                validate_hex_sha256(expected_manifest_sha, "expected_manifest_sha256")
                require(
                    actual_manifest_sha == expected_manifest_sha,
                    f"cpa-custom-archives-manifest.json sha256 mismatch: got {actual_manifest_sha}, want {expected_manifest_sha}",
                )
            cpa_manifest = json.loads(cpa_manifest_bytes.decode("utf-8"))
            lock = build_input_lock(
                cpamp_repo=args.cpamp_repo,
                cpamp_commit=args.cpamp_commit,
                cpamp_version=args.cpamp_version,
                cpa_archives_manifest=cpa_manifest,
                cpamp_upstream_base=args.cpamp_upstream_base,
                expected_abi_profile=_optional_nonempty(args.expected_abi_profile),
                cpa_manifest_sha256=actual_manifest_sha,
            )
            args.out.parent.mkdir(parents=True, exist_ok=True)
            args.out.write_bytes(canonical_bytes(lock))
            print(json.dumps({"inputLockSha256": sha256_digest(canonical_bytes(lock))}, indent=2))
            return 0

        if args.cmd == "verify-oci":
            lock = json.loads(args.input_lock.read_bytes())
            summary = verify_custom_oci_archive(
                args.oci,
                lock,
                root_license=args.root_license.read_bytes(),
                expected_source_inventory=args.source_inventory.read_bytes(),
            )
            if args.out is not None:
                args.out.parent.mkdir(parents=True, exist_ok=True)
                args.out.write_bytes(canonical_bytes(summary))
            print(json.dumps(summary, indent=2, sort_keys=True))
            return 0

        if args.cmd == "verify-remote-index":
            summary = json.loads(args.oci_summary.read_bytes())
            plat_raw: dict[str, bytes] = {}
            if args.platform_raw_amd64 is not None:
                plat_raw["linux/amd64"] = args.platform_raw_amd64.read_bytes()
            if args.platform_raw_arm64 is not None:
                plat_raw["linux/arm64"] = args.platform_raw_arm64.read_bytes()
            remote = verify_remote_index(
                oci_summary=summary,
                remote_index_raw=args.remote_index_raw.read_bytes(),
                image_repository=args.image_repo,
                image_tag=args.image_tag,
                platform_manifests_raw=plat_raw or None,
            )
            if args.out is not None:
                args.out.parent.mkdir(parents=True, exist_ok=True)
                args.out.write_bytes(canonical_bytes(remote))
            print(json.dumps(remote, indent=2, sort_keys=True))
            return 0

        if args.cmd == "render-compose":
            summary = json.loads(args.oci_summary.read_bytes())
            image_ref = f"{args.image_repo}:{args.image_tag}@{summary['manifestDigest']}"
            compose_bytes = render_custom_compose(image_ref).encode("utf-8")
            validate_custom_compose_text(compose_bytes.decode("utf-8"), expected_image_ref=image_ref)
            args.out.parent.mkdir(parents=True, exist_ok=True)
            args.out.write_bytes(compose_bytes)
            print(json.dumps({"composeSha256": sha256_digest(compose_bytes), "imageRef": image_ref}, indent=2))
            return 0

        if args.cmd == "build-receipt":
            lock = json.loads(args.input_lock.read_bytes())
            summary = json.loads(args.oci_summary.read_bytes())
            compat_raw = args.compat_report.read_bytes()
            compat_report = json.loads(compat_raw.decode("utf-8"))
            remote_verification = None
            if args.remote_digests is not None:
                remote_verification = json.loads(args.remote_digests.read_bytes().decode("utf-8"))
            image_ref = f"{args.image_repo}:{args.image_tag}@{summary['manifestDigest']}"
            compose_bytes = render_custom_compose(image_ref).encode("utf-8")
            args.compose_out.parent.mkdir(parents=True, exist_ok=True)
            args.compose_out.write_bytes(compose_bytes)
            receipt = build_release_receipt(
                input_lock=lock,
                image_repository=args.image_repo,
                image_tag=args.image_tag,
                manifest_digest=summary["manifestDigest"],
                platform_records=summary["platforms"],
                compose_bytes=compose_bytes,
                compatibility_tests=compat_report,
                remote_verification=remote_verification,
                compat_report_sha256=sha256_digest(compat_raw),
                previous_image_ref=_optional_nonempty(args.previous_image_ref),
                previous_receipt_sha256=_optional_nonempty(args.previous_receipt_sha256),
            )
            args.receipt_out.parent.mkdir(parents=True, exist_ok=True)
            args.receipt_out.write_bytes(canonical_bytes(receipt))
            print(json.dumps({"receiptSha256": sha256_digest(canonical_bytes(receipt)), "imageRef": image_ref}, indent=2))
            return 0
    except (ValueError, OSError, KeyError, TypeError, tarfile.TarError, json.JSONDecodeError) as exc:
        print("STOP: custom bundle manifest contract failed: " + str(exc), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
