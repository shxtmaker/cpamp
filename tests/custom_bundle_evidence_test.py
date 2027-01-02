#!/usr/bin/env python3
"""V34 acceptance tests for custom full-custom bundle evidence, two-layer manifest,
Dockerfile isolation, and fail-closed negative tamper checks."""

from __future__ import annotations

import gzip
import hashlib
import importlib.util
import io
import json
import os
import re
import struct
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path

if __package__:
    from .image_evidence_fixtures import ROOT, SHA, SOURCE, SOURCE_BYTES, VERSION, base_files, evidence, make_evidence
else:
    from image_evidence_fixtures import ROOT, SHA, SOURCE, SOURCE_BYTES, VERSION, base_files, evidence, make_evidence

manifest_spec = importlib.util.spec_from_file_location(
    "custom_bundle_manifest", ROOT / "bin/release/custom-bundle-manifest.py"
)
cbm = importlib.util.module_from_spec(manifest_spec)
assert manifest_spec is not None and manifest_spec.loader is not None
manifest_spec.loader.exec_module(cbm)

CUSTOM_CPAMP_REPO = "https://github.com/shxtmaker/cpamp"
CUSTOM_CPA_REPO = "https://github.com/shxtmaker/CLIProxyAPI"
CUSTOM_CPA_COMMIT = "eee60bb774b69958a2d3c0aa85ee7980350849fa"
CUSTOM_CPA_VERSION = "8.1.29-custom.eee60bb774b6"
CUSTOM_BUNDLE_VERSION = "2.0.2-custom.1"
CUSTOM_IMAGE_REPO = "ghcr.io/shxtmaker/cpamp-custom"
ROOT_LICENSE = (ROOT / "LICENSE").read_bytes()
SAMPLE_CPA_LICENSE = b"MIT License\nCustom paired CLIProxyAPI license fixture\n"


def make_elf64(machine: int, marker: bytes, *, include_pt_interp: bool = False) -> bytes:
    entry = 0x400080
    ehdr = bytearray(64)
    ehdr[0:7] = b"\x7fELF\x02\x01\x01"
    struct.pack_into("<HHI", ehdr, 16, 2, machine, 1)
    phnum = 2 if include_pt_interp else 1
    struct.pack_into("<QQQ", ehdr, 24, entry, 64, 0)
    struct.pack_into("<HHHHHH", ehdr, 52, 64, 56, phnum, 0, 0, 0)
    seg_offset = 256 if include_pt_interp else 128
    seg_data = b"\x90" * 16 + marker
    phdrs = struct.pack("<IIQQQQQQ", 1, 5, seg_offset, entry, entry, len(seg_data), len(seg_data), 0x1000)
    if include_pt_interp:
        interp = b"/lib64/ld-linux-x86-64.so.2\x00"
        interp_offset = seg_offset + len(seg_data)
        phdrs += struct.pack("<IIQQQQQQ", 3, 4, interp_offset, entry + len(seg_data), entry + len(seg_data), len(interp), len(interp), 1)
        seg_data = seg_data + interp
    return bytes(ehdr) + phdrs + b"\x00" * (seg_offset - len(ehdr) - len(phdrs)) + seg_data


def write_deterministic_targz(dest: Path, entries: dict[str, tuple[bytes, int]]) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    with open(dest, "wb") as raw_handle:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw_handle, mtime=0) as gz_handle:
            with tarfile.open(fileobj=gz_handle, mode="w", format=tarfile.PAX_FORMAT) as tf:
                for member_name in sorted(entries.keys()):
                    payload, mode = entries[member_name]
                    info = tarfile.TarInfo(name=member_name)
                    info.size = len(payload)
                    info.mode = mode
                    info.uid = 0
                    info.gid = 0
                    info.uname = "root"
                    info.gname = "root"
                    info.mtime = 0
                    tf.addfile(info, io.BytesIO(payload))


def synthesize_cpa_release_dir(
    dest: Path,
    binaries: dict[str, bytes],
    cpa_license: bytes,
    *,
    abi_profile: str = "static-no-plugin",
    cgo_enabled: bool | None = None,
    per_arch_abi_overrides: dict[str, tuple[str, bool]] | None = None,
    version: str = CUSTOM_CPA_VERSION,
    source_repo: str = CUSTOM_CPA_REPO,
    source_commit: str = CUSTOM_CPA_COMMIT,
    build_date: str = "2027-01-02T00:00:00Z",
) -> tuple[dict, str]:
    """Create a realistic CPA release directory matching scripts/build-custom-cpa-archives.py."""
    dest.mkdir(parents=True, exist_ok=True)
    if cgo_enabled is None:
        cgo_enabled = abi_profile != "static-no-plugin"
    lic_sha = hashlib.sha256(cpa_license).hexdigest()
    platform_records = {}
    checksum_lines = []
    per_arch_abi_overrides = per_arch_abi_overrides or {}

    for plat, spec_info in cbm.PLATFORM_SPECS.items():
        bin_bytes = binaries[plat]
        exe_sha = hashlib.sha256(bin_bytes).hexdigest()
        per_abi, per_cgo = per_arch_abi_overrides.get(plat, (abi_profile, cgo_enabled))
        per_manifest = {
            "schema_version": 1,
            "source_type": "custom-pinned",
            "source_repo": source_repo,
            "source_commit": source_commit,
            "upstream_base_commit": cbm.DEFAULT_CPA_UPSTREAM_BASE,
            "version": version,
            "build_date": build_date,
            "platform": plat,
            "goos": spec_info["goos"],
            "goarch": spec_info["goarch"],
            "asset_arch": spec_info["asset_arch"],
            "cgo_enabled": per_cgo,
            "abi_profile": per_abi,
            "executable_name": "cli-proxy-api",
            "executable_sha256": exe_sha,
            "artifact_id": f"sha256:{exe_sha}",
            "license_sha256": lic_sha,
            "required_capabilities": list(cbm.REQUIRED_CAPABILITIES),
        }
        per_manifest_bytes = cbm.canonical_bytes(per_manifest)
        arc_name = cbm.cpa_archive_filename(version, plat)
        arc_path = dest / arc_name
        write_deterministic_targz(
            arc_path,
            {
                "cli-proxy-api": (bin_bytes, 0o755),
                "LICENSE": (cpa_license, 0o444),
                "cpa-custom-manifest.json": (per_manifest_bytes, 0o444),
            },
        )
        arc_bytes = arc_path.read_bytes()
        arc_sha = hashlib.sha256(arc_bytes).hexdigest()
        checksum_lines.append((arc_name, arc_sha))
        platform_records[plat] = {
            "goos": spec_info["goos"],
            "goarch": spec_info["goarch"],
            "asset_arch": spec_info["asset_arch"],
            "archive_format": "tar.gz",
            "archive_name": arc_name,
            "archive_sha256": arc_sha,
            "archive_size": len(arc_bytes),
            "executable_name": "cli-proxy-api",
            "executable_sha256": exe_sha,
            "artifact_id": f"sha256:{exe_sha}",
            "license_sha256": lic_sha,
            "manifest_sha256": hashlib.sha256(per_manifest_bytes).hexdigest(),
        }

    checksum_lines.sort(key=lambda item: item[0])
    checksums_bytes = "".join(f"{digest}  {name}\n" for name, digest in checksum_lines).encode("utf-8")
    (dest / "checksums.txt").write_bytes(checksums_bytes)

    top = {
        "schema_version": 1,
        "source_type": "custom-pinned",
        "source_repo": source_repo,
        "source_commit": source_commit,
        "upstream_base_commit": cbm.DEFAULT_CPA_UPSTREAM_BASE,
        "version": version,
        "build_date": build_date,
        "cgo_enabled": cgo_enabled,
        "abi_profile": abi_profile,
        "license_sha256": lic_sha,
        "required_capabilities": list(cbm.REQUIRED_CAPABILITIES),
        "checksums_file": "checksums.txt",
        "checksums_sha256": hashlib.sha256(checksums_bytes).hexdigest(),
        "platforms": platform_records,
    }
    top_bytes = cbm.canonical_bytes(top)
    (dest / "cpa-custom-archives-manifest.json").write_bytes(top_bytes)
    return top, hashlib.sha256(top_bytes).hexdigest()


def run_manifest_cli(*args: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [sys.executable, str(ROOT / "bin/release/custom-bundle-manifest.py"), *args],
        cwd=ROOT,
        capture_output=True,
        text=True,
        env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"},
    )


def make_cpa_archives_manifest(binaries: dict[str, bytes], cpa_license: bytes) -> dict:
    lic_sha = hashlib.sha256(cpa_license).hexdigest()
    platforms = {}
    chk_lines = []
    for plat, asset_arch in (("linux/amd64", "amd64"), ("linux/arm64", "aarch64")):
        bin_bytes = binaries[plat]
        exe_sha = hashlib.sha256(bin_bytes).hexdigest()
        arc_name = f"CLIProxyAPI-custom_{CUSTOM_CPA_VERSION}_linux_{asset_arch}.tar.gz"
        arc_sha = hashlib.sha256(b"archive:" + bin_bytes).hexdigest()
        chk_lines.append((arc_name, arc_sha))
        platforms[plat] = {
            "archive_name": arc_name,
            "archive_sha256": arc_sha,
            "executable_sha256": exe_sha,
            "license_sha256": lic_sha,
        }
    chk_lines.sort(key=lambda item: item[0])
    chk_bytes = "".join(f"{d}  {n}\n" for n, d in chk_lines).encode("utf-8")
    return {
        "schema_version": 1,
        "source_type": "custom-pinned",
        "source_repo": CUSTOM_CPA_REPO,
        "source_commit": CUSTOM_CPA_COMMIT,
        "upstream_base_commit": cbm.DEFAULT_CPA_UPSTREAM_BASE,
        "version": CUSTOM_CPA_VERSION,
        "abi_profile": "static-no-plugin",
        "license_sha256": lic_sha,
        "checksums_sha256": hashlib.sha256(chk_bytes).hexdigest(),
        "required_capabilities": list(cbm.REQUIRED_CAPABILITIES),
        "platforms": platforms,
    }


def make_custom_cpamp_files(
    platform: str,
    cpa_binary: bytes,
    cpa_license: bytes,
    input_lock: dict,
    *,
    cpa_source_repo: str = CUSTOM_CPA_REPO,
    cpa_source_commit: str = CUSTOM_CPA_COMMIT,
    cpa_version: str = CUSTOM_CPA_VERSION,
    cpa_source_type: str = "custom-pinned",
    required_capabilities: list[str] | None = None,
) -> dict[str, bytes]:
    files = base_files("cpamp", cpa_bundled=True)
    machine = cbm.ELF_MACHINE[platform]
    for bin_name in ("cpamp-launcher", "cpamp", "cpamp-ingress", "cpamp-runtime-supervisor"):
        files[f"/usr/local/bin/{bin_name}"] = make_elf64(machine, f"{bin_name}:{platform}".encode())
    files["/usr/local/bin/cli-proxy-api"] = cpa_binary
    files["/usr/local/share/licenses/cpamp/LICENSE"] = ROOT_LICENSE
    files["/usr/local/share/licenses/cli-proxy-api/LICENSE"] = cpa_license
    files["/usr/local/share/cpamp/runtime/config.seed.yaml"] = b"config-version: 8\n"

    # Seed component notice inventories matching make_evidence("cpamp", ...) layout.
    for component in evidence.COMPONENTS["cpamp"]:
        data = b"original fixture dependency notice\n"
        notices = [{"path": "fixture/LICENSE", "sha256": evidence.digest(data)}]
        dependencies = [{"name": "example.test/module", "version": "v1.0.0", "notices": notices}]
        inputs, ecosystem, extra = {}, "go", {}
        if component in evidence.MODULES:
            stdlib = b"original fixture Go standard library notice\n"
            files[evidence.notice_path(component, "fixture/GO-LICENSE", "image")] = stdlib
            dependencies.append({
                "name": "Go standard library and bundled sources",
                "version": "go1.26.12",
                "notices": [{"path": "fixture/GO-LICENSE", "sha256": evidence.digest(stdlib)}],
            })
            inputs = {"go.mod": SOURCE["inputs"][evidence.MODULES[component] + "/go.mod"]}
        elif component == "web":
            ecosystem = "npm"
            bundled = b"original fixture bundled Web notice\n"
            dependencies = [
                {"name": "example-web", "version": "1.0.0", "notices": notices},
                {
                    "name": "example-bundled",
                    "version": "abc12345",
                    "sourceKind": "bundled-source",
                    "notices": [{"path": "fixture/BUNDLED-LICENSE", "sha256": evidence.digest(bundled)}],
                },
            ]
            files[evidence.notice_path(component, "fixture/BUNDLED-LICENSE", "image")] = bundled
            inputs = {
                name: SOURCE["inputs"][name]
                for name in (
                    "apps/web/package.json",
                    "package-lock.json",
                    "bin/release/third-party-license-sources/manifest.json",
                )
            }
        elif component == "glibc-runtime":
            ecosystem = "debian"
            dependencies = [{"name": "libc6", "version": "2.36-r1", "notices": notices}]
        else:
            ecosystem = "alpine"
            dependencies = [{
                "name": "musl",
                "version": "1.2.5-r1",
                "licenseExpression": "MIT",
                "evidence": evidence.ALPINE_METADATA_ONLY,
                "notices": [],
            }]
            extra = {
                "coveragePolicy": evidence.ALPINE_POLICY,
                "coverage": evidence.alpine_coverage(dependencies),
            }
        value = {
            "schemaVersion": 1,
            "component": component,
            "ecosystem": ecosystem,
            "inputs": inputs,
            "dependencies": dependencies,
            **extra,
        }
        files[evidence.notice_path(component, "inventory.json", "image")] = evidence.encoded(value)
        files[evidence.notice_path(component, "fixture/LICENSE", "image")] = data

    artifact = {
        "schemaVersion": 1,
        "engine": "cpa",
        "version": cpa_version,
        "artifactId": evidence.digest(cpa_binary),
        "sourceType": cpa_source_type,
        "sourceRepo": cpa_source_repo,
        "sourceCommit": cpa_source_commit,
        "requiredCapabilities": list(cbm.REQUIRED_CAPABILITIES) if required_capabilities is None else required_capabilities,
    }
    files["/usr/local/share/cpamp/runtime/cpa-artifact.json"] = evidence.encoded(artifact)

    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        for rel, payload in files.items():
            dest = root / rel.lstrip("/")
            dest.parent.mkdir(parents=True, exist_ok=True)
            dest.write_bytes(payload)
        src_inv = root / "source.json"
        src_inv.write_bytes(SOURCE_BYTES)
        evidence.build(
            root,
            "cpamp",
            input_lock["cpamp"]["version"],
            input_lock["cpamp"]["sourceCommit"],
            platform,
            src_inv,
            cpa_source_type="custom-pinned",
            cpa_source_repo=cpa_source_repo,
            cpa_source_commit=cpa_source_commit,
            cpa_allowlist=input_lock,
        )
        return {
            "/" + p.relative_to(root).as_posix(): p.read_bytes()
            for p in root.rglob("*")
            if p.is_file() and p != src_inv
        }


def build_synthetic_multiarch_oci(
    dest: Path,
    per_platform_files: dict[str, dict[str, bytes]],
    input_lock: dict,
    *,
    env_override: list[str] | None = None,
    labels_override: dict[str, str] | None = None,
) -> None:
    blobs: dict[str, bytes] = {}

    def put_blob(data: bytes) -> tuple[str, int]:
        d = cbm.sha256_digest(data)
        blobs[d] = data
        return d, len(data)

    plat_descriptors = []
    for plat in cbm.PLATFORMS:
        layer_buf = io.BytesIO()
        with tarfile.open(fileobj=layer_buf, mode="w") as lt:
            for abs_path, payload in sorted(per_platform_files[plat].items()):
                info = tarfile.TarInfo(name=abs_path.lstrip("/"))
                info.size = len(payload)
                info.mode = 0o755 if abs_path.startswith("/usr/local/bin/") else 0o444
                info.mtime = 0
                lt.addfile(info, io.BytesIO(payload))
        uncompressed = layer_buf.getvalue()
        diff_id = cbm.sha256_digest(uncompressed)
        gz_buf = io.BytesIO()
        with gzip.GzipFile(filename="", mode="wb", fileobj=gz_buf, mtime=0) as gz:
            gz.write(uncompressed)
        layer_digest, layer_size = put_blob(gz_buf.getvalue())

        labels = {
            "org.opencontainers.image.version": input_lock["cpamp"]["version"],
            "org.opencontainers.image.revision": input_lock["cpamp"]["sourceCommit"],
            "org.opencontainers.image.source": evidence.SOURCE,
            "io.cpamp.bundle.flavor": "full-custom",
            "io.cpamp.cpa.source_type": "custom-pinned",
            "io.cpamp.cpa.source_repo": input_lock["cpa"]["repository"],
            "io.cpamp.cpa.source_commit": input_lock["cpa"]["sourceCommit"],
            "io.cpamp.cpa.version": input_lock["cpa"]["version"],
        }
        if labels_override:
            labels.update(labels_override)
        env_list = [
            "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
            "CPAMP_BUNDLE_FLAVOR=full-custom",
            "CPAMP_EXT_WRITE_MODE=observe",
            "CPAMP_EXT_ENABLED_ACTIONS=",
        ]
        if env_override is not None:
            env_list = list(env_override)
        cfg_obj = {
            "architecture": cbm.PLATFORM_ARCH[plat],
            "os": "linux",
            "config": {
                "Entrypoint": ["/usr/local/bin/cpamp-launcher"],
                "Env": env_list,
                "Labels": labels,
            },
            "rootfs": {"type": "layers", "diff_ids": [diff_id]},
        }
        cfg_digest, cfg_size = put_blob(cbm.canonical_bytes(cfg_obj))
        manifest_obj = {
            "schemaVersion": 2,
            "mediaType": cbm.MANIFEST_TYPE,
            "config": {"mediaType": cbm.CONFIG_TYPE, "digest": cfg_digest, "size": cfg_size},
            "layers": [{"mediaType": cbm.LAYER_GZIP, "digest": layer_digest, "size": layer_size}],
        }
        man_digest, man_size = put_blob(cbm.canonical_bytes(manifest_obj))
        plat_descriptors.append({
            "mediaType": cbm.MANIFEST_TYPE,
            "digest": man_digest,
            "size": man_size,
            "platform": {"os": "linux", "architecture": cbm.PLATFORM_ARCH[plat]},
        })

    image_index = {
        "schemaVersion": 2,
        "mediaType": cbm.INDEX_TYPE,
        "manifests": plat_descriptors,
    }
    idx_digest, idx_size = put_blob(cbm.canonical_bytes(image_index))
    top_index = {
        "schemaVersion": 2,
        "manifests": [{"mediaType": cbm.INDEX_TYPE, "digest": idx_digest, "size": idx_size}],
    }

    with tarfile.open(dest, mode="w") as out_tf:
        def add(name: str, data: bytes) -> None:
            info = tarfile.TarInfo(name=name)
            info.size = len(data)
            info.mode = 0o644
            info.mtime = 0
            out_tf.addfile(info, io.BytesIO(data))

        add("oci-layout", b'{"imageLayoutVersion":"1.0.0"}\n')
        add("index.json", cbm.canonical_bytes(top_index))
        for d, data in sorted(blobs.items()):
            add("blobs/sha256/" + d[7:], data)


class CustomBundleV34Tests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory(prefix="cpamp-v34-test-")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.binaries = {
            "linux/amd64": make_elf64(62, b"custom-cpa-amd64"),
            "linux/arm64": make_elf64(183, b"custom-cpa-arm64"),
        }
        self.cpa_manifest = make_cpa_archives_manifest(self.binaries, SAMPLE_CPA_LICENSE)
        self.input_lock = cbm.build_input_lock(
            cpamp_repo=CUSTOM_CPAMP_REPO,
            cpamp_commit=SHA,
            cpamp_version=CUSTOM_BUNDLE_VERSION,
            cpa_archives_manifest=self.cpa_manifest,
        )

    def test_dockerfile_preserves_official_default_full_and_adds_isolated_full_custom(self) -> None:
        text = (ROOT / "Dockerfile").read_text(encoding="utf-8")
        stage_names = [
            header.split(" AS ")[-1].strip()
            for part in re.split(r"(?m)^FROM ", text)[1:]
            for header in [part.partition("\n")[0]]
        ]
        self.assertEqual(stage_names[-1], "full", "default untargeted Dockerfile stage must remain official full")
        for expected in ("cpa-v8-download", "glibc-runtime", "slim-evidence", "full-evidence", "slim",
                         "cpa-custom-input", "glibc-runtime-custom", "full-custom-evidence", "full-custom", "full"):
            self.assertIn(expected, stage_names)
        self.assertLess(stage_names.index("full-custom"), stage_names.index("full"))
        self.assertIn("--cpa-source-type custom-pinned", text)
        self.assertIn("CPAMP_BUNDLE_FLAVOR=full-custom", text)
        self.assertIn("CPAMP_EXT_WRITE_MODE=observe", text)

    def test_repo_custom_compose_is_isolated_and_fail_closed(self) -> None:
        custom_compose = (ROOT / "docker-compose.custom.yml").read_text(encoding="utf-8")
        cbm.validate_custom_compose_text(custom_compose, allow_env_placeholder=True)
        official_compose = (ROOT / "docker-compose.yml").read_text(encoding="utf-8")
        self.assertIn("target: full", official_compose)
        self.assertNotIn("full-custom", official_compose)

    def test_custom_pinned_provenance_positive_and_cross_source_rejections(self) -> None:
        files = make_custom_cpamp_files("linux/amd64", self.binaries["linux/amd64"], SAMPLE_CPA_LICENSE, self.input_lock)
        provenance = json.loads(files[evidence.PROVENANCE])
        cpa_item = [item for item in provenance["components"] if item["name"] == "cpa"][0]
        self.assertEqual(provenance["cpaSourceType"], "custom-pinned")
        self.assertEqual(provenance["bundleFlavor"], "full-custom")
        self.assertEqual(cpa_item["source"], "custom-pinned")
        self.assertEqual(cpa_item["sourceRepo"], CUSTOM_CPA_REPO)
        self.assertEqual(cpa_item["sourceCommit"], CUSTOM_CPA_COMMIT)
        self.assertNotIn("release", cpa_item)

        # Positive: custom-pinned validator with Layer 1 allowlist passes.
        evidence.validate_provenance(
            provenance, "cpamp", CUSTOM_BUNDLE_VERSION, SHA, files.__getitem__,
            cpa_bundled=True, require_base_abi=True,
            cpa_source_type="custom-pinned", cpa_allowlist=self.input_lock,
        )

        # Negative 1: official validator MUST reject custom-pinned provenance.
        with self.assertRaisesRegex(ValueError, "official provenance validator rejects"):
            evidence.validate_provenance(
                provenance, "cpamp", CUSTOM_BUNDLE_VERSION, SHA, files.__getitem__,
                cpa_bundled=True, require_base_abi=True, cpa_source_type="official",
            )

        # Negative 2: official provenance MUST be rejected by custom-pinned validator.
        off_map = make_evidence("cpamp", base_files("cpamp", cpa_bundled=True), platform="linux/amd64")
        off_prov = json.loads(off_map[evidence.PROVENANCE])
        with self.assertRaisesRegex(ValueError, "cpaSourceType=custom-pinned"):
            evidence.validate_provenance(
                off_prov, "cpamp", VERSION, SHA, off_map.__getitem__,
                cpa_bundled=True, cpa_source_type="custom-pinned", cpa_allowlist=self.input_lock,
            )

        # Negative 3: UNPINNED_LOCAL_CPA / allow_unpinned MUST be rejected on custom-pinned.
        with self.assertRaisesRegex(ValueError, "cannot be combined with allow_unpinned"):
            evidence.validate_provenance(
                provenance, "cpamp", CUSTOM_BUNDLE_VERSION, SHA, files.__getitem__,
                allow_unpinned=True, cpa_source_type="custom-pinned",
            )
        tampered_unpinned = dict(provenance, status="UNPINNED_LOCAL_CPA")
        with self.assertRaisesRegex(ValueError, "UNPINNED_LOCAL_CPA"):
            evidence.validate_provenance(
                tampered_unpinned, "cpamp", CUSTOM_BUNDLE_VERSION, SHA, files.__getitem__,
                cpa_source_type="custom-pinned",
            )

        # Negative 4: custom-pinned impersonating official CLIProxyAPI repo MUST fail closed.
        with self.assertRaisesRegex(ValueError, "must not impersonate the official CLIProxyAPI repository"):
            evidence.validate_custom_cpa_repo(evidence.CPA_SOURCE)

        # Negative 5: allowlist rejects wrong CPA binary digest / wrong LICENSE / wrong commit / missing capability.
        bad_lock_digest = json.loads(json.dumps(self.input_lock))
        bad_lock_digest["cpa"]["platforms"]["linux/amd64"]["artifactId"] = "sha256:" + "0" * 64
        bad_lock_digest["cpa"]["platforms"]["linux/amd64"]["executableSha256"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "binary digest differs from allowlist"):
            evidence.validate_provenance(
                provenance, "cpamp", CUSTOM_BUNDLE_VERSION, SHA, files.__getitem__,
                cpa_source_type="custom-pinned", cpa_allowlist=bad_lock_digest,
            )

        bad_lock_lic = json.loads(json.dumps(self.input_lock))
        bad_lock_lic["cpa"]["platforms"]["linux/amd64"]["licenseSha256"] = "f" * 64
        with self.assertRaisesRegex(ValueError, "LICENSE digest differs from allowlist"):
            evidence.validate_provenance(
                provenance, "cpamp", CUSTOM_BUNDLE_VERSION, SHA, files.__getitem__,
                cpa_source_type="custom-pinned", cpa_allowlist=bad_lock_lic,
            )

        bad_lock_caps = json.loads(json.dumps(self.input_lock))
        bad_lock_caps["cpa"]["requiredCapabilities"] = ["lease_guard_v1", "diagnostic_binding_v1"]
        with self.assertRaisesRegex(ValueError, "missing required extension capabilities"):
            cbm.validate_input_lock(bad_lock_caps)

    def test_two_layer_manifest_and_dual_arch_oci_positive_and_tamper_rejection(self) -> None:
        per_plat = {
            plat: make_custom_cpamp_files(plat, self.binaries[plat], SAMPLE_CPA_LICENSE, self.input_lock)
            for plat in cbm.PLATFORMS
        }
        oci_path = self.root / "full-custom.oci.tar"
        build_synthetic_multiarch_oci(oci_path, per_plat, self.input_lock)

        summary = cbm.verify_custom_oci_archive(
            oci_path, self.input_lock, root_license=ROOT_LICENSE, expected_source_inventory=SOURCE_BYTES
        )
        image_ref = f"{CUSTOM_IMAGE_REPO}:{CUSTOM_BUNDLE_VERSION}@{summary['manifestDigest']}"
        compose_bytes = cbm.render_custom_compose(image_ref).encode("utf-8")
        receipt = cbm.build_release_receipt(
            input_lock=self.input_lock,
            image_repository=CUSTOM_IMAGE_REPO,
            image_tag=CUSTOM_BUNDLE_VERSION,
            manifest_digest=summary["manifestDigest"],
            platform_records=summary["platforms"],
            compose_bytes=compose_bytes,
            compatibility_tests={"status": "passed", "suite": "v01-v35"},
            previous_image_ref=f"{CUSTOM_IMAGE_REPO}:2.0.2-custom.0@sha256:{'a' * 64}",
            previous_receipt_sha256=f"sha256:{'b' * 64}",
        )
        cbm.validate_release_receipt(receipt, self.input_lock, compose_bytes=compose_bytes)

        # Tamper 1: Layer 2 receipt pointing to altered Layer 1 input lock fails closed.
        mutated_lock = json.loads(json.dumps(self.input_lock))
        mutated_lock["cpamp"]["version"] = "2.0.2-custom.999"
        with self.assertRaisesRegex(ValueError, "inputLockSha256 differs"):
            cbm.validate_release_receipt(receipt, mutated_lock, compose_bytes=compose_bytes)

        # Tamper 2: Swapped arm64 ELF inside amd64 image layer fails closed.
        swapped_files = {
            "linux/amd64": dict(per_plat["linux/amd64"]),
            "linux/arm64": dict(per_plat["linux/arm64"]),
        }
        swapped_files["linux/amd64"]["/usr/local/bin/cli-proxy-api"] = self.binaries["linux/arm64"]
        bad_oci = self.root / "bad-swap.oci.tar"
        build_synthetic_multiarch_oci(bad_oci, swapped_files, self.input_lock)
        with self.assertRaisesRegex(ValueError, "is not linux/amd64 ELF64"):
            cbm.verify_custom_oci_archive(bad_oci, self.input_lock, root_license=ROOT_LICENSE, expected_source_inventory=SOURCE_BYTES)

        # Tamper 3: Missing CPAMP_BUNDLE_FLAVOR=full-custom env fails closed.
        bad_env_oci = self.root / "bad-env.oci.tar"
        build_synthetic_multiarch_oci(bad_env_oci, per_plat, self.input_lock, env_override=["CPAMP_EXT_WRITE_MODE=observe"])
        with self.assertRaisesRegex(ValueError, "missing CPAMP_BUNDLE_FLAVOR=full-custom"):
            cbm.verify_custom_oci_archive(bad_env_oci, self.input_lock, root_license=ROOT_LICENSE, expected_source_inventory=SOURCE_BYTES)

        # Tamper 4: Compose using :latest, unpinned tag, official repo, or guarded default fails closed.
        for bad_ref in (
            f"{CUSTOM_IMAGE_REPO}:latest@sha256:{'1' * 64}",
            f"{CUSTOM_IMAGE_REPO}:2.0.2-custom.1",
            f"seakee/cpamp:2.0.2-custom.1@sha256:{'1' * 64}",
        ):
            with self.assertRaises(ValueError):
                cbm.render_custom_compose(bad_ref)
        bad_compose = compose_bytes.decode("utf-8").replace(
            "CPAMP_EXT_WRITE_MODE: '${CPAMP_EXT_WRITE_MODE:-observe}'",
            "CPAMP_EXT_WRITE_MODE: 'guarded'",
        )
        with self.assertRaisesRegex(ValueError, "default CPAMP_EXT_WRITE_MODE to observe"):
            cbm.validate_custom_compose_text(bad_compose, expected_image_ref=image_ref)

    def test_live_dual_arch_cpa_archives_integration(self) -> None:
        live_dir = os.environ.get("CPA_CUSTOM_ARCHIVES_DIR", "").strip()
        if not live_dir:
            self.skipTest("CPA_CUSTOM_ARCHIVES_DIR not set")
        archive_dir = Path(live_dir)
        cpa_manifest = json.loads((archive_dir / "cpa-custom-archives-manifest.json").read_bytes())
        lock = cbm.build_input_lock(
            cpamp_repo=CUSTOM_CPAMP_REPO,
            cpamp_commit=SHA,
            cpamp_version=CUSTOM_BUNDLE_VERSION,
            cpa_archives_manifest=cpa_manifest,
        )
        real_bins = {}
        real_license = None
        for plat in cbm.PLATFORMS:
            arc_path = archive_dir / cpa_manifest["platforms"][plat]["archive_name"]
            with tarfile.open(arc_path, "r:gz") as tf:
                real_bins[plat] = tf.extractfile("cli-proxy-api").read()
                real_license = tf.extractfile("LICENSE").read()
        assert real_license is not None
        per_plat = {
            plat: make_custom_cpamp_files(
                plat,
                real_bins[plat],
                real_license,
                lock,
                cpa_source_repo=cpa_manifest["source_repo"],
                cpa_source_commit=cpa_manifest["source_commit"],
                cpa_version=cpa_manifest["version"],
            )
            for plat in cbm.PLATFORMS
        }
        oci_path = self.root / "live-full-custom.oci.tar"
        build_synthetic_multiarch_oci(oci_path, per_plat, lock)
        summary = cbm.verify_custom_oci_archive(
            oci_path, lock, root_license=ROOT_LICENSE, expected_source_inventory=SOURCE_BYTES
        )
        self.assertEqual(summary["platforms"]["linux/amd64"]["cpaArtifactId"],
                         lock["cpa"]["platforms"]["linux/amd64"]["artifactId"])
        self.assertEqual(summary["platforms"]["linux/arm64"]["cpaArtifactId"],
                         lock["cpa"]["platforms"]["linux/arm64"]["artifactId"])
        image_ref = f"{CUSTOM_IMAGE_REPO}:{CUSTOM_BUNDLE_VERSION}@{summary['manifestDigest']}"
        compose_bytes = cbm.render_custom_compose(image_ref).encode("utf-8")
        receipt = cbm.build_release_receipt(
            input_lock=lock,
            image_repository=CUSTOM_IMAGE_REPO,
            image_tag=CUSTOM_BUNDLE_VERSION,
            manifest_digest=summary["manifestDigest"],
            platform_records=summary["platforms"],
            compose_bytes=compose_bytes,
            compatibility_tests={"status": "passed", "suite": "v34-live-real-cpa-archives"},
        )
        cbm.validate_release_receipt(receipt, lock, compose_bytes=compose_bytes)

    def test_cli_end_to_end_verify_cpa_inputs_lock_verify_oci_remote_and_receipt(self) -> None:
        cpa_dir = self.root / "cpa-static-release"
        out_dir = self.root / "pipeline-out"
        out_dir.mkdir(parents=True, exist_ok=True)
        top_manifest, manifest_sha = synthesize_cpa_release_dir(
            cpa_dir, self.binaries, SAMPLE_CPA_LICENSE, abi_profile="static-no-plugin"
        )
        amd_rec = top_manifest["platforms"]["linux/amd64"]
        arm_rec = top_manifest["platforms"]["linux/arm64"]

        # 1. verify-cpa-inputs against realistic static-no-plugin archives
        verify_out = out_dir / "cpa-inputs-verified.json"
        p_verify = run_manifest_cli(
            "verify-cpa-inputs",
            "--cpa-dir", str(cpa_dir),
            "--expected-manifest-sha256", manifest_sha,
            "--expected-source-repo", CUSTOM_CPA_REPO,
            "--expected-source-commit", CUSTOM_CPA_COMMIT,
            "--expected-version", CUSTOM_CPA_VERSION,
            "--expected-abi-profile", "static-no-plugin",
            "--expected-archive-sha256-amd64", amd_rec["archive_sha256"],
            "--expected-archive-sha256-arm64", arm_rec["archive_sha256"],
            "--expected-executable-sha256-amd64", amd_rec["executable_sha256"],
            "--expected-executable-sha256-arm64", arm_rec["executable_sha256"],
            "--expected-license-sha256", top_manifest["license_sha256"],
            "--out", str(verify_out),
        )
        self.assertEqual(p_verify.returncode, 0, p_verify.stderr)
        verified_cpa = json.loads(verify_out.read_text(encoding="utf-8"))
        self.assertTrue(verified_cpa["verified"])
        self.assertEqual(verified_cpa["abiProfile"], "static-no-plugin")
        self.assertFalse(verified_cpa["cgoEnabled"])
        self.assertEqual(
            verified_cpa["requiredCapabilities"],
            ["lease_guard_v1", "diagnostic_binding_v1", "group_binding_guard_v1"],
        )

        # 2. lock-inputs (alias of build-input-lock)
        lock_path = out_dir / "custom-input-lock.json"
        p_lock = run_manifest_cli(
            "lock-inputs",
            "--cpa-manifest", str(cpa_dir / "cpa-custom-archives-manifest.json"),
            "--expected-manifest-sha256", manifest_sha,
            "--expected-abi-profile", "static-no-plugin",
            "--cpamp-repo", CUSTOM_CPAMP_REPO,
            "--cpamp-commit", SHA,
            "--cpamp-version", CUSTOM_BUNDLE_VERSION,
            "--out", str(lock_path),
        )
        self.assertEqual(p_lock.returncode, 0, p_lock.stderr)
        lock = json.loads(lock_path.read_text(encoding="utf-8"))
        self.assertEqual(lock["cpa"]["abiProfile"], "static-no-plugin")
        self.assertEqual(lock["cpa"]["manifestSha256"], manifest_sha)
        self.assertEqual(
            lock["cpa"]["requiredCapabilities"],
            ["lease_guard_v1", "diagnostic_binding_v1", "group_binding_guard_v1"],
        )

        # 3. verify-oci on synthetic dual-arch full-custom.oci.tar
        per_plat = {
            plat: make_custom_cpamp_files(plat, self.binaries[plat], SAMPLE_CPA_LICENSE, lock)
            for plat in cbm.PLATFORMS
        }
        oci_path = out_dir / "full-custom.oci.tar"
        build_synthetic_multiarch_oci(oci_path, per_plat, lock)
        summary_path = out_dir / "oci-summary.json"
        src_inv_path = out_dir / "source-inventory.json"
        src_inv_path.write_bytes(SOURCE_BYTES)
        p_oci = run_manifest_cli(
            "verify-oci",
            "--oci", str(oci_path),
            "--input-lock", str(lock_path),
            "--root-license", str(ROOT / "LICENSE"),
            "--source-inventory", str(src_inv_path),
            "--out", str(summary_path),
        )
        self.assertEqual(p_oci.returncode, 0, p_oci.stderr)
        summary = json.loads(summary_path.read_text(encoding="utf-8"))

        # 4. verify-remote-index against exact raw index & per-platform manifests from OCI tar
        with tarfile.open(oci_path, mode="r:*") as tf:
            idx_raw = tf.extractfile("blobs/sha256/" + summary["manifestDigest"][7:]).read()
            amd_raw = tf.extractfile("blobs/sha256/" + summary["platforms"]["linux/amd64"]["manifestDigest"][7:]).read()
            arm_raw = tf.extractfile("blobs/sha256/" + summary["platforms"]["linux/arm64"]["manifestDigest"][7:]).read()
        (out_dir / "remote-index.raw.json").write_bytes(idx_raw)
        (out_dir / "remote-amd64.raw.json").write_bytes(amd_raw)
        (out_dir / "remote-arm64.raw.json").write_bytes(arm_raw)
        remote_digests_path = out_dir / "remote-digests.json"
        p_remote = run_manifest_cli(
            "verify-remote-index",
            "--oci-summary", str(summary_path),
            "--remote-index-raw", str(out_dir / "remote-index.raw.json"),
            "--platform-raw-amd64", str(out_dir / "remote-amd64.raw.json"),
            "--platform-raw-arm64", str(out_dir / "remote-arm64.raw.json"),
            "--image-repo", CUSTOM_IMAGE_REPO,
            "--image-tag", CUSTOM_BUNDLE_VERSION,
            "--out", str(remote_digests_path),
        )
        self.assertEqual(p_remote.returncode, 0, p_remote.stderr)
        remote_digests = json.loads(remote_digests_path.read_text(encoding="utf-8"))
        self.assertTrue(remote_digests["verified"])
        self.assertTrue(remote_digests["platforms"]["linux/amd64"]["platformManifestVerified"])
        self.assertTrue(remote_digests["platforms"]["linux/arm64"]["platformManifestVerified"])

        # 5. render-compose and build-receipt with real passed compat-report.json
        compose_path = out_dir / "docker-compose.custom.yml"
        p_compose = run_manifest_cli(
            "render-compose",
            "--oci-summary", str(summary_path),
            "--image-repo", CUSTOM_IMAGE_REPO,
            "--image-tag", CUSTOM_BUNDLE_VERSION,
            "--out", str(compose_path),
        )
        self.assertEqual(p_compose.returncode, 0, p_compose.stderr)
        image_ref = f"{CUSTOM_IMAGE_REPO}:{CUSTOM_BUNDLE_VERSION}@{summary['manifestDigest']}"
        prev_ref = f"{CUSTOM_IMAGE_REPO}:2.0.2-custom.0@sha256:{'a' * 64}"
        prev_receipt_sha = f"sha256:{'b' * 64}"
        compat_report = {
            "schemaVersion": 1,
            "suite": "stage6-full-custom-live-compat-v1",
            "status": "passed",
            "imageRef": image_ref,
            "manifestDigest": summary["manifestDigest"],
            "checks": {
                "startupAndBinaryIntegrity": {"status": "passed"},
                "capabilities": {
                    "status": "passed",
                    "required": list(cbm.RUNTIME_COMPAT_REQUIRED_CAPABILITIES),
                },
                "excludedModelsIsolation": {
                    "status": "passed",
                    "postReloadAvailability": {
                        "oauth": {"modelA": False, "modelB": False},
                        "apikey": {"modelA": True, "modelB": False},
                    },
                },
                "composeAndRemotePull": {"status": "passed"},
                "rollbackTarget": {"status": "passed", "optional": True, "previousImageRef": prev_ref},
            },
        }
        compat_path = out_dir / "compat-report.json"
        compat_bytes = cbm.canonical_bytes(compat_report)
        compat_path.write_bytes(compat_bytes)

        receipt_path = out_dir / "custom-release-receipt.json"
        p_receipt = run_manifest_cli(
            "build-receipt",
            "--input-lock", str(lock_path),
            "--oci-summary", str(summary_path),
            "--compat-report", str(compat_path),
            "--remote-digests", str(remote_digests_path),
            "--image-repo", CUSTOM_IMAGE_REPO,
            "--image-tag", CUSTOM_BUNDLE_VERSION,
            "--compose-out", str(compose_path),
            "--receipt-out", str(receipt_path),
            "--previous-image-ref", prev_ref,
            "--previous-receipt-sha256", prev_receipt_sha,
        )
        self.assertEqual(p_receipt.returncode, 0, p_receipt.stderr)
        receipt = json.loads(receipt_path.read_text(encoding="utf-8"))
        cbm.validate_release_receipt(receipt, lock, compose_bytes=compose_path.read_bytes())
        self.assertEqual(receipt["compatibilityTests"], compat_report)
        self.assertEqual(receipt["compatibilityReportSha256"], cbm.sha256_digest(compat_bytes))
        self.assertEqual(receipt["remoteVerification"], remote_digests)
        self.assertEqual(receipt["rollback"]["previousImageRef"], prev_ref)
        self.assertEqual(receipt["rollback"]["previousReceiptSha256"], prev_receipt_sha)

    def test_abi_profile_mismatch_fails_before_input_lock_generation(self) -> None:
        cpa_dir = self.root / "cpa-abi-mismatch"
        top_manifest, manifest_sha = synthesize_cpa_release_dir(
            cpa_dir, self.binaries, SAMPLE_CPA_LICENSE, abi_profile="static-no-plugin"
        )
        amd_rec = top_manifest["platforms"]["linux/amd64"]
        arm_rec = top_manifest["platforms"]["linux/arm64"]

        # 1. verify-cpa-inputs fails immediately when expected abi_profile differs from real manifest
        p_abi = run_manifest_cli(
            "verify-cpa-inputs",
            "--cpa-dir", str(cpa_dir),
            "--expected-manifest-sha256", manifest_sha,
            "--expected-source-repo", CUSTOM_CPA_REPO,
            "--expected-source-commit", CUSTOM_CPA_COMMIT,
            "--expected-version", CUSTOM_CPA_VERSION,
            "--expected-abi-profile", "glibc-2.17-plugin",
            "--expected-archive-sha256-amd64", amd_rec["archive_sha256"],
            "--expected-archive-sha256-arm64", arm_rec["archive_sha256"],
            "--expected-executable-sha256-amd64", amd_rec["executable_sha256"],
            "--expected-executable-sha256-arm64", arm_rec["executable_sha256"],
            "--expected-license-sha256", top_manifest["license_sha256"],
        )
        self.assertNotEqual(p_abi.returncode, 0)
        self.assertIn("abi_profile mismatch", p_abi.stderr)

        # 2. lock-inputs also refuses mismatched --expected-abi-profile and writes NO lock file
        lock_out = self.root / "must-not-exist-lock.json"
        p_lock_bad = run_manifest_cli(
            "lock-inputs",
            "--cpa-manifest", str(cpa_dir / "cpa-custom-archives-manifest.json"),
            "--expected-manifest-sha256", manifest_sha,
            "--expected-abi-profile", "glibc-2.17-plugin",
            "--cpamp-repo", CUSTOM_CPAMP_REPO,
            "--cpamp-commit", SHA,
            "--cpamp-version", CUSTOM_BUNDLE_VERSION,
            "--out", str(lock_out),
        )
        self.assertNotEqual(p_lock_bad.returncode, 0)
        self.assertIn("abi_profile mismatch", p_lock_bad.stderr)
        self.assertFalse(lock_out.exists(), "input lock must not be generated on abi_profile mismatch")

        # 3. Per-archive cpa-custom-manifest.json abi_profile mismatch fails closed
        per_arch_dir = self.root / "cpa-per-arch-abi-mismatch"
        top_per, sha_per = synthesize_cpa_release_dir(
            per_arch_dir,
            self.binaries,
            SAMPLE_CPA_LICENSE,
            abi_profile="static-no-plugin",
            per_arch_abi_overrides={"linux/arm64": ("glibc-2.17-plugin", True)},
        )
        with self.assertRaisesRegex(ValueError, "per-arch abi_profile mismatch"):
            cbm.verify_cpa_inputs(
                cpa_dir=per_arch_dir,
                expected_manifest_sha256=sha_per,
                expected_source_repo=CUSTOM_CPA_REPO,
                expected_source_commit=CUSTOM_CPA_COMMIT,
                expected_version=CUSTOM_CPA_VERSION,
                expected_abi_profile="static-no-plugin",
                expected_archive_sha256={
                    plat: top_per["platforms"][plat]["archive_sha256"] for plat in cbm.PLATFORMS
                },
                expected_executable_sha256={
                    plat: top_per["platforms"][plat]["executable_sha256"] for plat in cbm.PLATFORMS
                },
                expected_license_sha256=top_per["license_sha256"],
            )

        # 4. Dynamically linked ELF64 (with PT_INTERP) masquerading as static-no-plugin fails closed
        dyn_bins = {
            "linux/amd64": make_elf64(62, b"dynamic-cpa-amd64", include_pt_interp=True),
            "linux/arm64": self.binaries["linux/arm64"],
        }
        dyn_dir = self.root / "cpa-dynamic-masquerade"
        top_dyn, sha_dyn = synthesize_cpa_release_dir(
            dyn_dir, dyn_bins, SAMPLE_CPA_LICENSE, abi_profile="static-no-plugin"
        )
        with self.assertRaisesRegex(ValueError, "PT_INTERP"):
            cbm.verify_cpa_inputs(
                cpa_dir=dyn_dir,
                expected_manifest_sha256=sha_dyn,
                expected_source_repo=CUSTOM_CPA_REPO,
                expected_source_commit=CUSTOM_CPA_COMMIT,
                expected_version=CUSTOM_CPA_VERSION,
                expected_abi_profile="static-no-plugin",
                expected_archive_sha256={
                    plat: top_dyn["platforms"][plat]["archive_sha256"] for plat in cbm.PLATFORMS
                },
                expected_executable_sha256={
                    plat: top_dyn["platforms"][plat]["executable_sha256"] for plat in cbm.PLATFORMS
                },
                expected_license_sha256=top_dyn["license_sha256"],
            )

        # 5. Tampered cpa_manifest_sha256 fails closed
        with self.assertRaisesRegex(ValueError, "cpa-custom-archives-manifest.json sha256 mismatch"):
            cbm.verify_cpa_inputs(
                cpa_dir=cpa_dir,
                expected_manifest_sha256="0" * 64,
                expected_source_repo=CUSTOM_CPA_REPO,
                expected_source_commit=CUSTOM_CPA_COMMIT,
                expected_version=CUSTOM_CPA_VERSION,
                expected_abi_profile="static-no-plugin",
                expected_archive_sha256={plat: top_manifest["platforms"][plat]["archive_sha256"] for plat in cbm.PLATFORMS},
                expected_executable_sha256={plat: top_manifest["platforms"][plat]["executable_sha256"] for plat in cbm.PLATFORMS},
                expected_license_sha256=top_manifest["license_sha256"],
            )

    def test_build_receipt_requires_passed_compat_report_and_verifies_remote_digests(self) -> None:
        out_dir = self.root / "receipt-negative"
        out_dir.mkdir(parents=True, exist_ok=True)
        lock_path = out_dir / "custom-input-lock.json"
        lock_path.write_bytes(cbm.canonical_bytes(self.input_lock))

        per_plat = {
            plat: make_custom_cpamp_files(plat, self.binaries[plat], SAMPLE_CPA_LICENSE, self.input_lock)
            for plat in cbm.PLATFORMS
        }
        oci_path = out_dir / "full-custom.oci.tar"
        build_synthetic_multiarch_oci(oci_path, per_plat, self.input_lock)
        summary = cbm.verify_custom_oci_archive(
            oci_path, self.input_lock, root_license=ROOT_LICENSE, expected_source_inventory=SOURCE_BYTES
        )
        summary_path = out_dir / "oci-summary.json"
        summary_path.write_bytes(cbm.canonical_bytes(summary))
        compose_path = out_dir / "docker-compose.custom.yml"
        receipt_path = out_dir / "custom-release-receipt.json"
        image_ref = f"{CUSTOM_IMAGE_REPO}:{CUSTOM_BUNDLE_VERSION}@{summary['manifestDigest']}"

        # 1. Omitting --compat-report must fail non-zero and write no receipt
        p_missing_flag = run_manifest_cli(
            "build-receipt",
            "--input-lock", str(lock_path),
            "--oci-summary", str(summary_path),
            "--image-repo", CUSTOM_IMAGE_REPO,
            "--image-tag", CUSTOM_BUNDLE_VERSION,
            "--compose-out", str(compose_path),
            "--receipt-out", str(receipt_path),
        )
        self.assertNotEqual(p_missing_flag.returncode, 0)
        self.assertIn("--compat-report", p_missing_flag.stderr)
        self.assertFalse(receipt_path.exists())

        # 2. Non-existent --compat-report file must fail non-zero
        p_missing_file = run_manifest_cli(
            "build-receipt",
            "--input-lock", str(lock_path),
            "--oci-summary", str(summary_path),
            "--compat-report", str(out_dir / "does-not-exist.json"),
            "--image-repo", CUSTOM_IMAGE_REPO,
            "--image-tag", CUSTOM_BUNDLE_VERSION,
            "--compose-out", str(compose_path),
            "--receipt-out", str(receipt_path),
        )
        self.assertNotEqual(p_missing_file.returncode, 0)
        self.assertFalse(receipt_path.exists())

        # 3. Compat report with status != "passed" must fail non-zero
        for bad_report in (
            {"status": "failed", "imageRef": image_ref, "manifestDigest": summary["manifestDigest"]},
            {"status": "skipped", "imageRef": image_ref, "manifestDigest": summary["manifestDigest"]},
            {
                "status": "passed",
                "imageRef": image_ref,
                "manifestDigest": summary["manifestDigest"],
                "checks": {"excludedModelsIsolation": {"status": "failed"}},
            },
            {
                "status": "passed",
                "imageRef": f"{CUSTOM_IMAGE_REPO}:9.9.9-custom.1@sha256:{'c' * 64}",
                "manifestDigest": summary["manifestDigest"],
            },
        ):
            bad_path = out_dir / "bad-compat.json"
            bad_path.write_bytes(cbm.canonical_bytes(bad_report))
            p_bad = run_manifest_cli(
                "build-receipt",
                "--input-lock", str(lock_path),
                "--oci-summary", str(summary_path),
                "--compat-report", str(bad_path),
                "--image-repo", CUSTOM_IMAGE_REPO,
                "--image-tag", CUSTOM_BUNDLE_VERSION,
                "--compose-out", str(compose_path),
                "--receipt-out", str(receipt_path),
            )
            self.assertNotEqual(p_bad.returncode, 0, f"expected failure for {bad_report!r}")
            self.assertFalse(receipt_path.exists())

        # 4. verify_remote_index rejects mismatched remote index or platform digest
        with tarfile.open(oci_path, mode="r:*") as tf:
            idx_raw = tf.extractfile("blobs/sha256/" + summary["manifestDigest"][7:]).read()
        with self.assertRaisesRegex(ValueError, "remote multi-arch index digest mismatch"):
            cbm.verify_remote_index(
                oci_summary=summary,
                remote_index_raw=idx_raw + b" ",
                image_repository=CUSTOM_IMAGE_REPO,
                image_tag=CUSTOM_BUNDLE_VERSION,
            )

        # 5. previous_receipt_sha256 without previous_image_ref fails closed
        good_compat = out_dir / "good-compat.json"
        good_compat.write_bytes(cbm.canonical_bytes({
            "status": "passed",
            "imageRef": image_ref,
            "manifestDigest": summary["manifestDigest"],
        }))
        p_bad_rollback = run_manifest_cli(
            "build-receipt",
            "--input-lock", str(lock_path),
            "--oci-summary", str(summary_path),
            "--compat-report", str(good_compat),
            "--image-repo", CUSTOM_IMAGE_REPO,
            "--image-tag", CUSTOM_BUNDLE_VERSION,
            "--compose-out", str(compose_path),
            "--receipt-out", str(receipt_path),
            "--previous-receipt-sha256", f"sha256:{'d' * 64}",
        )
        self.assertNotEqual(p_bad_rollback.returncode, 0)
        self.assertIn("previousReceiptSha256 requires previousImageRef", p_bad_rollback.stderr)

    def test_build_custom_bundle_workflow_enforces_r01_and_r02_contracts(self) -> None:
        wf_path = ROOT / ".github/workflows/build-custom-bundle.yml"
        wf_text = wf_path.read_text(encoding="utf-8")

        # R02: No fabricated cpa-manifest.json with hardcoded glibc-2.17-plugin
        self.assertNotIn("cpa-manifest.json", wf_text)
        self.assertIn("cpa_abi_profile:", wf_text)
        self.assertIn("default: 'static-no-plugin'", wf_text)
        self.assertIn("cpa_manifest_sha256:", wf_text)
        self.assertIn("previous_image_ref:", wf_text)
        self.assertIn("previous_receipt_sha256:", wf_text)
        self.assertIn("cpa-custom-archives-manifest.json", wf_text)
        self.assertIn("verify-cpa-inputs", wf_text)
        self.assertIn("lock-inputs", wf_text)

        # R01: Minimal permissions, verified OCI push via skopeo, remote digest check, live compat gate & receipt binding
        self.assertIn("packages: write", wf_text)
        self.assertIn("docker/login-action@", wf_text)
        self.assertIn("skopeo copy --all --preserve-digests", wf_text)
        self.assertIn("skopeo inspect --raw", wf_text)
        self.assertIn("verify-remote-index", wf_text)
        self.assertIn("render-compose", wf_text)
        self.assertIn("--compat-report", wf_text)
        self.assertIn("--remote-digests", wf_text)
        for cap in cbm.RUNTIME_COMPAT_REQUIRED_CAPABILITIES:
            self.assertIn(cap, wf_text)

        # Compile every inline Python heredoc inside the workflow to verify syntax and indentation.
        blocks = re.findall(r"<<'PY'\n(.*?)\n\s*PY\b", wf_text, re.DOTALL)
        self.assertGreaterEqual(len(blocks), 2, "expected inline Python blocks in build-custom-bundle.yml")
        for idx, block in enumerate(blocks):
            lines = block.splitlines()
            indents = [len(line) - len(line.lstrip(" ")) for line in lines if line.strip()]
            strip_n = min(indents) if indents else 0
            dedented = "\n".join(line[strip_n:] if len(line) >= strip_n else "" for line in lines) + "\n"
            compile(dedented, f"build-custom-bundle.yml#python-block-{idx}", "exec")


if __name__ == "__main__":
    unittest.main()
