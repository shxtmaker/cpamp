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
PLATFORMS = ("linux/amd64", "linux/arm64")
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
PINNED_IMAGE_REF_RE = re.compile(
    r"^([A-Za-z0-9][A-Za-z0-9._/-]*\/[A-Za-z0-9._-]+):([A-Za-z0-9][A-Za-z0-9._+-]{0,127})@(sha256:[0-9a-f]{64})$"
)
INDEX_TYPE = "application/vnd.oci.image.index.v1+json"
MANIFEST_TYPE = "application/vnd.oci.image.manifest.v1+json"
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


def sha256_digest(data: bytes) -> str:
    return "sha256:" + hashlib.sha256(data).hexdigest()


def canonical_bytes(value: dict) -> bytes:
    return (json.dumps(value, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode("utf-8")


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
        "cpa": {
            "sourceType": CPA_SOURCE_TYPE,
            "repository": cpa_repo,
            "sourceCommit": cpa_commit,
            "upstreamBaseCommit": cpa_base,
            "version": cpa_version,
            "abiProfile": cpa_archives_manifest.get("abi_profile", "static-no-plugin"),
            "checksumsSha256": cpa_archives_manifest.get("checksums_sha256", ""),
            "licenseSha256": cpa_archives_manifest.get("license_sha256", ""),
            "requiredCapabilities": list(REQUIRED_CAPABILITIES),
            "platforms": cpa_platforms,
        },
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
    require(HEX_SHA_RE.fullmatch(cpa.get("checksumsSha256", "")) is not None, "invalid cpa.checksumsSha256")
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


def build_release_receipt(
    *,
    input_lock: dict,
    image_repository: str,
    image_tag: str,
    manifest_digest: str,
    platform_records: dict,
    compose_bytes: bytes,
    compatibility_tests: dict,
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

    require(
        type(compatibility_tests) is dict and compatibility_tests.get("status") == "passed",
        "release receipt requires passed compatibilityTests",
    )
    rollback: dict[str, str | None] = {
        "previousImageRef": previous_image_ref,
        "previousReceiptSha256": previous_receipt_sha256,
    }
    if previous_image_ref is not None:
        parse_custom_pinned_image_ref(previous_image_ref)
    if previous_receipt_sha256 is not None:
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
    require(type(compat) is dict and compat.get("status") == "passed", "receipt compatibilityTests must be passed")
    rollback = receipt.get("rollback")
    require(type(rollback) is dict, "receipt missing rollback section")
    if rollback.get("previousImageRef") is not None:
        parse_custom_pinned_image_ref(rollback["previousImageRef"])
    if rollback.get("previousReceiptSha256") is not None:
        require(SHA_RE.fullmatch(rollback["previousReceiptSha256"]) is not None, "invalid previousReceiptSha256")
    return receipt


def _check_elf64(data: bytes, platform: str, name: str) -> None:
    expected_machine = ELF_MACHINE[platform]
    require(len(data) >= 64 and data[:7] == b"\x7fELF\x02\x01\x01", f"invalid ELF64 header: {name}")
    elf_type, machine, version = struct.unpack_from("<HHI", data, 16)
    require(elf_type in (2, 3) and machine == expected_machine and version == 1,
            f"binary is not {platform} ELF64: {name}")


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
                    _check_elf64(files[path_], plat, path_)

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


def main() -> int:
    repo_root = Path(__file__).resolve().parents[2]
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_lock = sub.add_parser("build-input-lock")
    p_lock.add_argument("--cpa-manifest", type=Path, required=True)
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

    p_receipt = sub.add_parser("build-receipt")
    p_receipt.add_argument("--input-lock", type=Path, required=True)
    p_receipt.add_argument("--oci-summary", type=Path, required=True)
    p_receipt.add_argument("--image-repo", required=True)
    p_receipt.add_argument("--image-tag", required=True)
    p_receipt.add_argument("--compose-out", type=Path, required=True)
    p_receipt.add_argument("--receipt-out", type=Path, required=True)
    p_receipt.add_argument("--compat-suite", default="v01-v35-custom-bundle")
    p_receipt.add_argument("--previous-image-ref")
    p_receipt.add_argument("--previous-receipt-sha256")

    args = parser.parse_args()
    try:
        if args.cmd == "build-input-lock":
            cpa_manifest = json.loads(args.cpa_manifest.read_bytes())
            lock = build_input_lock(
                cpamp_repo=args.cpamp_repo,
                cpamp_commit=args.cpamp_commit,
                cpamp_version=args.cpamp_version,
                cpa_archives_manifest=cpa_manifest,
                cpamp_upstream_base=args.cpamp_upstream_base,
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

        if args.cmd == "build-receipt":
            lock = json.loads(args.input_lock.read_bytes())
            summary = json.loads(args.oci_summary.read_bytes())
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
                compatibility_tests={"status": "passed", "suite": args.compat_suite},
                previous_image_ref=args.previous_image_ref,
                previous_receipt_sha256=args.previous_receipt_sha256,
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
