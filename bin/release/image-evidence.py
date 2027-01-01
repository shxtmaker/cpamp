#!/usr/bin/env python3
"""Build and validate deterministic, byte-bound provenance and notices.

The same contract covers OCI images and the Native package; only the layout
roots differ. These are unsigned source claims, not protected-producer
attestations or legal approval.
"""
import argparse
import hashlib
import json
import re
import tarfile
from pathlib import Path, PurePosixPath
SOURCE = "https://github.com/cpamp-hq/cpamp"
CPA_SOURCE = "https://github.com/router-for-me/CLIProxyAPI"
CPA_SOURCE_TYPE_OFFICIAL = "official"
CPA_SOURCE_TYPE_CUSTOM_PINNED = "custom-pinned"
CUSTOM_PINNED_CPA_SOURCE = "custom-pinned"
CUSTOM_BUNDLE_FLAVOR = "full-custom"
CUSTOM_REQUIRED_CAPABILITIES = (
    "lease_guard_v1",
    "diagnostic_binding_v1",
    "group_binding_guard_v1",
)
GITHUB_REPO_RE = re.compile(r"^https://github\.com/([A-Za-z0-9._-]+)/([A-Za-z0-9._-]+)$")
COMMIT_RE = re.compile(r"^[0-9a-f]{40}$")
HEX_SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
# An image carries these paths inside the container root; the Native tarball
# carries the same relative layout under its package root.
LAYOUTS = {
    "image": {
        "licenseRoot": "/usr/local/share/licenses/",
        "inventory": "/usr/local/share/cpamp/release/third-party-inventory.txt",
        "provenance": "/usr/local/share/cpamp/provenance.json",
        "sourceInventory": "/usr/local/share/cpamp/release/source-dependency-inventory.json",
        "binRoot": "/usr/local/bin/",
        "artifact": "/usr/local/share/cpamp/runtime/cpa-artifact.json",
        "webManifest": "/usr/local/share/cpamp/release/fullweb-manifest.json",
        "baseAbi": "/usr/local/share/cpamp/release/base-abi.json",
        "platforms": ("linux/amd64", "linux/arm64"),
    },
    "native": {
        "licenseRoot": "share/licenses/",
        "inventory": "share/cpamp/release/third-party-inventory.txt",
        "provenance": "share/cpamp/provenance.json",
        "sourceInventory": "share/cpamp/release/source-dependency-inventory.json",
        "binRoot": "bin/",
        "artifact": "share/cpamp/runtime/cpa-artifact.json",
        "webManifest": "share/cpamp/release/fullweb-manifest.json",
        "baseAbi": "share/cpamp/release/base-abi.json",
        "platforms": (
            "linux/amd64",
            "linux/arm64",
            "darwin/amd64",
            "darwin/arm64",
            "windows/amd64",
            "windows/arm64",
        ),
    },
}
LICENSE_ROOT = LAYOUTS["image"]["licenseRoot"]
INVENTORY = LAYOUTS["image"]["inventory"]
PROVENANCE = LAYOUTS["image"]["provenance"]
SOURCE_INVENTORY = LAYOUTS["image"]["sourceInventory"]
BASE_ABI = LAYOUTS["image"]["baseAbi"]
BASE_ABI_EPOCH = 1
COMPONENTS = {"manager": ("manager", "web", "base-image"),
              "ingress": ("ingress", "base-image"),
              "runtime": ("runtime-supervisor", "base-image"),
              "cpamp": ("manager", "web", "ingress", "runtime-supervisor", "base-image", "glibc-runtime"),
              # A tarball cannot own the host OS, so it has no base-image
              # component: it ships only the licenses of the Go modules and
              # the embedded Web closure it actually links.
              "native": ("manager", "web", "ingress", "runtime-supervisor")}
BINARIES = {"manager": (("manager", "cpamp"),),
            "ingress": (("ingress", "cpamp-ingress"),),
            "runtime": (("runtime-supervisor", "cpamp-runtime-supervisor"), ("cpa", "cli-proxy-api")),
            "cpamp": (("launcher", "cpamp-launcher"),
                      ("manager", "cpamp"),
                      ("ingress", "cpamp-ingress"),
                      ("runtime-supervisor", "cpamp-runtime-supervisor"),
                      ("cpa", "cli-proxy-api")),
            "native": (("manager", "cpamp"),
                       ("ingress", "cpamp-ingress"),
                       ("runtime-supervisor", "cpamp-runtime-supervisor"),
                       ("cpa", "cli-proxy-api"))}
PROVENANCE_COMPONENTS = {"manager": ("manager", "web"),
                         "ingress": ("ingress",),
                         "runtime": ("runtime-supervisor", "cpa"),
                         "cpamp": ("launcher", "manager", "ingress", "runtime-supervisor", "cpa", "web"),
                         "native": ("manager", "ingress", "runtime-supervisor", "cpa", "web")}
ROLE_TARGET = {role: ("native" if role == "native" else "image") for role in COMPONENTS}
MODULES = {"manager": "apps/manager-server", "ingress": "apps/ingress",
           "runtime-supervisor": "apps/runtime-supervisor"}
BINARY_MODULES = {**MODULES, "launcher": "apps/runtime-supervisor"}
SHA = re.compile(r"^sha256:[0-9a-f]{64}$")
VERIFIED_STATUS = "VERIFIED_LICENSE_COLLECTION"
# A v2 Native package built with a CPA artifact that is not the Dockerfile pin
# may still exist for local verification, but it is never release evidence: it
# must not claim the official release or a verified status.
UNPINNED_STATUS = "UNPINNED_LOCAL_CPA"
UNPINNED_CPA_SOURCE = "local-unpinned-cpa"
# Go, Web and Debian base-image components must carry original license or
# copyright texts, so a missing original fails the build. Alpine's installed
# APK database only promises an SPDX expression per package; its evidence
# states whether packaged originals were also available.
ALPINE_POLICY = "apk-license-metadata-and-available-packaged-notices"
ALPINE_METADATA_ONLY = "installed-apk-database-metadata-only"
ALPINE_PACKAGED = "installed-apk-database-and-packaged-notices"
ORIGINAL_TEXT_POLICY = "original-license-texts-fail-closed"
# The base OS of each role is fixed by its Dockerfile. Binding it here keeps a
# runtime image from being relabelled as Alpine database-metadata coverage.
BASE_ECOSYSTEMS = {"manager": "alpine", "ingress": "alpine", "runtime": "debian", "cpamp": "alpine"}


def require(condition, message):
    if not condition:
        raise ValueError(message)


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


def encoded(value):
    return (json.dumps(value, indent=2, sort_keys=True, ensure_ascii=False) + "\n").encode()


def identity(version, commit):
    require(isinstance(version, str) and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]{0,127}", version)
            and version.lower() != "unknown", "VERSION must be non-empty and not unknown")
    require(isinstance(commit, str) and re.fullmatch(r"[0-9a-f]{40}", commit),
            "SOURCE_COMMIT must be an exact non-unknown 40-hex commit")


def validate_custom_cpa_repo(repo_url):
    require(isinstance(repo_url, str), "custom-pinned CPA sourceRepo must be a string")
    match = GITHUB_REPO_RE.fullmatch(repo_url)
    require(match is not None, "custom-pinned CPA sourceRepo must be a canonical https://github.com/<owner>/<repo> URL")
    owner, repo = match.groups()
    require(owner not in (".", "..") and repo not in (".", ".."), "unsafe custom-pinned CPA sourceRepo")
    require(repo_url.lower() != CPA_SOURCE.lower(),
            "custom-pinned CPA sourceRepo must not impersonate the official CLIProxyAPI repository")
    return repo_url


def normalize_custom_cpa_allowlist(raw):
    require(type(raw) is dict, "custom CPA allowlist must be a JSON object")
    schema_ver = raw.get("schemaVersion", raw.get("schema_version"))
    require(type(schema_ver) is int and schema_ver == 1, "invalid custom CPA allowlist schemaVersion")
    # Accept either a dedicated allowlist object or a Layer 1 input lock manifest.
    cpa_section = raw.get("cpa") if raw.get("layer") == "pre-build-input-lock" else raw
    require(type(cpa_section) is dict, "custom CPA allowlist missing cpa section")
    source_type = cpa_section.get("sourceType", cpa_section.get("source_type", raw.get("cpaSourceType")))
    require(source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED,
            "custom CPA allowlist must declare sourceType=custom-pinned")
    repos_raw = cpa_section.get("allowedRepositories")
    if repos_raw is None:
        single_repo = cpa_section.get("repository", cpa_section.get("sourceRepo", cpa_section.get("source_repo")))
        repos_raw = [single_repo] if single_repo is not None else []
    require(isinstance(repos_raw, list) and len(repos_raw) > 0, "custom CPA allowlist requires at least one repository")
    allowed_repos = tuple(validate_custom_cpa_repo(repo) for repo in repos_raw)
    source_commit = cpa_section.get("sourceCommit", cpa_section.get("source_commit"))
    require(isinstance(source_commit, str) and COMMIT_RE.fullmatch(source_commit) is not None,
            "custom CPA allowlist requires a 40-hex sourceCommit")
    version = cpa_section.get("version")
    require(isinstance(version, str) and re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._+-]{0,127}", version)
            and version.lower() not in ("latest", "unknown"),
            "custom CPA allowlist requires a valid non-mutable version")
    req_caps = cpa_section.get("requiredCapabilities", cpa_section.get("required_capabilities"))
    require(isinstance(req_caps, list) and set(CUSTOM_REQUIRED_CAPABILITIES) <= set(req_caps),
            "custom CPA allowlist missing required extension capabilities")
    platforms_raw = cpa_section.get("platforms")
    require(type(platforms_raw) is dict and set(platforms_raw.keys()) == set(LAYOUTS["image"]["platforms"]),
            "custom CPA allowlist must pin exact linux/amd64 and linux/arm64 platforms")
    platforms = {}
    for plat in LAYOUTS["image"]["platforms"]:
        entry = platforms_raw[plat]
        require(type(entry) is dict, "invalid custom CPA allowlist platform entry: " + plat)
        artifact_id = entry.get("artifactId", entry.get("artifact_id"))
        exe_sha = entry.get("executableSha256", entry.get("executable_sha256"))
        if artifact_id is None and isinstance(exe_sha, str) and HEX_SHA256_RE.fullmatch(exe_sha):
            artifact_id = "sha256:" + exe_sha
        require(isinstance(artifact_id, str) and SHA.fullmatch(artifact_id) is not None,
                "invalid custom CPA allowlist artifactId for " + plat)
        if exe_sha is not None:
            require(isinstance(exe_sha, str) and ("sha256:" + exe_sha) == artifact_id,
                    "custom CPA allowlist executableSha256 differs from artifactId for " + plat)
        lic_sha = entry.get("licenseSha256", entry.get("license_sha256",
                  cpa_section.get("licenseSha256", cpa_section.get("license_sha256"))))
        require(isinstance(lic_sha, str) and HEX_SHA256_RE.fullmatch(lic_sha) is not None,
                "invalid custom CPA allowlist licenseSha256 for " + plat)
        platforms[plat] = {"artifactId": artifact_id, "licenseSha256": lic_sha}
    return {
        "sourceType": CPA_SOURCE_TYPE_CUSTOM_PINNED,
        "allowedRepositories": allowed_repos,
        "sourceCommit": source_commit,
        "version": version,
        "requiredCapabilities": tuple(CUSTOM_REQUIRED_CAPABILITIES),
        "platforms": platforms,
    }


def layout(role):
    return LAYOUTS[ROLE_TARGET[role]]


def binary_filename(binary, platform):
    if isinstance(platform, str) and platform.startswith("windows/"):
        return binary + ".exe"
    return binary


def notice_path(component, relative, target="image"):
    require(target in LAYOUTS, "unknown evidence layout: " + str(target))
    require(isinstance(relative, str) and relative and not relative.startswith("/") and "\\" not in relative,
            "unsafe license inventory path")
    parts = PurePosixPath(relative).parts
    require(parts and all(part not in ("", ".", "..") for part in parts), "unsafe license inventory path")
    return LAYOUTS[target]["licenseRoot"] + component + "/" + relative

def alpine_coverage(dependencies):
    with_notices = sum(1 for dep in dependencies if dep["notices"])
    return {"packages": len(dependencies), "metadataOnlyPackages": len(dependencies) - with_notices,
            "packagedNoticePackages": with_notices}


def license_coverage(components):
    # The aggregate inventory and provenance must state, per component, whether
    # full original texts are enforced or only the Alpine metadata boundary.
    result = {}
    for name, entry in components.items():
        inventory = entry["inventory"]
        dependencies = inventory["dependencies"]
        if name == "base-image" and inventory.get("ecosystem") == "alpine":
            result[name] = {"policy": ALPINE_POLICY, "originalTexts": "available-packaged-notices-only",
                            **alpine_coverage(dependencies)}
        elif name in ("base-image", "glibc-runtime") and inventory.get("ecosystem") == "debian":
            result[name] = {"policy": "debian-copyright-files-fail-closed",
                            "originalTexts": "complete-for-installed-packages",
                            "packages": len(dependencies)}
        else:
            result[name] = {"policy": ORIGINAL_TEXT_POLICY,
                            "originalTexts": "complete-for-installed-dependencies",
                            "packages": len(dependencies)}
    return result


def validate_inventory(value, role, read_file, expected_source=None, allow_unpinned=False, cpa_bundled=True, require_cpa_license=None):
    lay = layout(role)
    target = ROLE_TARGET[role]
    allowed_status = (VERIFIED_STATUS, UNPINNED_STATUS) if allow_unpinned else (VERIFIED_STATUS,)
    require(type(value) is dict and type(value.get("schemaVersion")) is int and
            value["schemaVersion"] == 1 and
            value.get("status") in allowed_status, "unverified third-party inventory")
    require(value.get("role") == role and type(value.get("components")) is dict and
            set(value["components"]) == set(COMPONENTS[role]), "incomplete component license inventory")
    source_bytes = read_file(lay["sourceInventory"])
    require(value.get("sourceInventorySHA256") == digest(source_bytes), "source dependency inventory hash mismatch")
    if expected_source is not None:
        require(source_bytes == expected_source, "source dependency inventory differs from checked source")
    source = json.loads(source_bytes)
    require(type(source) is dict and type(source.get("schemaVersion")) is int and
            source["schemaVersion"] == 1 and source.get("status") == "SOURCE_MANIFESTS_VERIFIED" and
            type(source.get("inputs")) is dict, "invalid source dependency inventory")
    require("bin/release/third-party-license-sources/manifest.json" in source["inputs"],
            "source dependency inventory is missing the bundled license manifest input")
    require(isinstance(source.get("webBundledSources"), list) and source["webBundledSources"],
            "source dependency inventory is missing webBundledSources")
    for component, entry in value["components"].items():
        raw = read_file(notice_path(component, "inventory.json", target))
        require(digest(raw) == entry.get("inventorySHA256"), "component inventory hash mismatch: " + component)
        inventory = json.loads(raw)
        require(type(inventory) is dict and inventory == entry.get("inventory") and
                type(inventory.get("schemaVersion")) is int and inventory["schemaVersion"] == 1 and
                inventory.get("component") == component and isinstance(inventory.get("dependencies"), list)
                and inventory["dependencies"], "empty or invalid license component: " + component)
        if component == "base-image":
            require(inventory.get("ecosystem") == BASE_ECOSYSTEMS[role],
                    "base-image ecosystem differs from the image role: " + component)
        elif component == "glibc-runtime":
            require(inventory.get("ecosystem") == "debian",
                    "glibc-runtime ecosystem must be debian: " + component)
        if component in MODULES:
            for name in ("go.mod", "go.sum"):
                key = MODULES[component] + "/" + name
                if key in source["inputs"]:
                    require(inventory.get("inputs", {}).get(name) == source["inputs"][key],
                            "Go license inputs differ from source: " + component)
        elif component == "web":
            bundled_manifest = "bin/release/third-party-license-sources/manifest.json"
            expected_inputs = {name: source["inputs"][name]
                               for name in ("apps/web/package.json", "package-lock.json", bundled_manifest)}
            web_inputs = inventory.get("inputs", {})
            for name in ("apps/web/package.json", "package-lock.json", bundled_manifest):
                require(web_inputs.get(name) == expected_inputs[name],
                        "Web license inputs differ from source: " + name)
        identities = set()
        notice_paths = set()
        for dep in inventory["dependencies"]:
            require(isinstance(dep.get("name"), str) and dep["name"] and
                    isinstance(dep.get("version"), str) and dep["version"], "missing dependency identity")
            key = dep["name"], dep["version"]
            require(key not in identities, "duplicate dependency identity")
            identities.add(key)
            require(isinstance(dep.get("notices"), list), "missing dependency notices")
            if component == "base-image" and inventory.get("ecosystem") == "alpine":
                require(isinstance(dep.get("licenseExpression"), str) and dep["licenseExpression"].strip(),
                        "missing installed Alpine license expression: " + dep["name"])
                require(dep.get("evidence") == (ALPINE_PACKAGED if dep["notices"] else ALPINE_METADATA_ONLY),
                        "invalid installed Alpine license evidence: " + dep["name"])
                owner = (PurePosixPath("packaged-notices") / dep["name"]).parts
                for notice in dep["notices"]:
                    parts = PurePosixPath(str(notice.get("path", ""))).parts
                    require(len(parts) > len(owner) and parts[:len(owner)] == owner,
                            "Alpine notice path does not belong to its package: " + dep["name"])
            else:
                require(dep["notices"], "missing original dependency license/NOTICE")
            for notice in dep["notices"]:
                path = notice_path(component, notice.get("path"), target)
                require(path not in notice_paths, "notice file claimed by multiple dependencies: " + path)
                notice_paths.add(path)
                notice_bytes = read_file(path)
                require(len(notice_bytes) > 0, "empty license text: " + path)
                require(SHA.fullmatch(notice.get("sha256", "")) and
                        digest(notice_bytes) == notice["sha256"], "license text hash mismatch: " + path)
        if component in MODULES:
            expected = {(item["name"], item["version"]) for item in source["goModules"][component]}
            require(expected <= identities, "incomplete declared Go module coverage: " + component)
            require(any(name == "Go standard library and bundled sources" for name, _ in identities),
                    "missing Go standard-library license")
        elif component == "web":
            require(set(source["webDependencies"]) <= {name for name, _ in identities},
                    "incomplete direct Web dependency coverage")
            expected_bundled = {(item["name"], item["version"])
                                for item in source["webBundledSources"]}
            require(expected_bundled <= identities,
                    "incomplete bundled Web source notice coverage")
        if component == "base-image" and inventory.get("ecosystem") == "alpine":
            require(inventory.get("coveragePolicy") == ALPINE_POLICY and
                    inventory.get("coverage") == alpine_coverage(inventory["dependencies"]),
                    "Alpine license coverage summary mismatch: " + component)
    require(value.get("licenseCoverage") == license_coverage(value["components"]),
            "license coverage summary differs from component inventories")
    require(read_file(lay["licenseRoot"] + "cpamp/LICENSE"), "missing CPAMP LICENSE")
    need_cpa_license = (any(name == "cpa" for name, _ in BINARIES[role]) and cpa_bundled) if require_cpa_license is None else require_cpa_license
    if need_cpa_license:
        require(read_file(lay["licenseRoot"] + "cli-proxy-api/LICENSE"), "missing CPA LICENSE")

def validate_base_abi(value, role, expected_platform=None):
    lay = layout(role)
    require(type(value) is dict and set(value) == {"schema_version", "base_epoch", "platform"},
            "invalid base-abi.json schema")
    require(type(value.get("schema_version")) is int and value["schema_version"] == 1,
            "invalid base-abi schema_version")
    require(type(value.get("base_epoch")) is int and value["base_epoch"] >= 1,
            "invalid base-abi base_epoch")
    require(value.get("platform") in lay["platforms"], "invalid base-abi platform")
    if expected_platform is not None:
        require(value.get("platform") == expected_platform, "base-abi platform mismatch")


def validate_provenance(value, role, version, commit, read_file, allow_unpinned=False, cpa_bundled=None, require_base_abi=False, cpa_source_type=CPA_SOURCE_TYPE_OFFICIAL, cpa_allowlist=None):
    lay = layout(role)
    identity(version, commit)
    require(cpa_source_type in (CPA_SOURCE_TYPE_OFFICIAL, CPA_SOURCE_TYPE_CUSTOM_PINNED),
            "unsupported cpa_source_type: " + str(cpa_source_type))
    if cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED:
        require(not allow_unpinned, "custom-pinned CPA evidence cannot be combined with allow_unpinned")
        require(role == "cpamp", "custom-pinned CPA evidence is only valid for the cpamp image role")
    parsed_allowlist = normalize_custom_cpa_allowlist(cpa_allowlist) if cpa_allowlist is not None else None
    if parsed_allowlist is not None:
        require(cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED,
                "custom CPA allowlist requires cpa_source_type=custom-pinned")
    require(type(value) is dict and type(value.get("schemaVersion")) is int and value["schemaVersion"] == 1,
            "invalid provenance schemaVersion")
    require(value.get("role") == role and value.get("version") == version and
            value.get("sourceCommit") == commit and value.get("source") == SOURCE,
            "provenance source/version identity mismatch")
    if role == "native":
        # Release evidence is verified or explicitly local; the release
        # validator never accepts the local marker.
        expected_status = UNPINNED_STATUS if allow_unpinned else VERIFIED_STATUS
        require(value.get("status") == expected_status, "unverified provenance status")
    else:
        require(value.get("status") != UNPINNED_STATUS, "image provenance must never claim UNPINNED_LOCAL_CPA")
    if cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED:
        require(value.get("cpaSourceType") == CPA_SOURCE_TYPE_CUSTOM_PINNED,
                "custom-pinned provenance must declare cpaSourceType=custom-pinned")
        require(value.get("bundleFlavor") == CUSTOM_BUNDLE_FLAVOR,
                "custom-pinned provenance must declare bundleFlavor=full-custom")
    else:
        require(value.get("cpaSourceType", CPA_SOURCE_TYPE_OFFICIAL) == CPA_SOURCE_TYPE_OFFICIAL,
                "official provenance validator rejects non-official cpaSourceType")
        require(value.get("bundleFlavor") != CUSTOM_BUNDLE_FLAVOR,
                "official provenance validator rejects full-custom bundleFlavor")
    require(value.get("platform") in lay["platforms"], "invalid provenance platform")
    aggregate = read_file(lay["inventory"])
    require(value.get("licenseInventorySHA256") == digest(aggregate), "provenance inventory hash mismatch")
    coverage = json.loads(aggregate).get("licenseCoverage")
    require(isinstance(coverage, dict) and coverage and value.get("licenseCoverage") == coverage,
            "provenance license coverage differs from aggregate inventory")
    if cpa_bundled is None:
        cpa_bundled = value.get("cpaBundled", True) if role == "cpamp" else True
    require(type(cpa_bundled) is bool and (cpa_bundled or role == "cpamp"), "invalid cpaBundled claim")
    if cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED:
        require(cpa_bundled is True, "custom-pinned image evidence requires bundled CPA")
    components = value.get("components")
    expected = [name for name in PROVENANCE_COMPONENTS[role] if cpa_bundled or name != "cpa"]
    require(isinstance(components, list) and [item.get("name") for item in components] == expected,
            "incomplete provenance components")
    if role == "cpamp" and not cpa_bundled:
        artifact = json.loads(read_file(lay["artifact"]))
        require(artifact.get("schemaVersion") == 1 and artifact.get("engine") == "cpa" and
                isinstance(artifact.get("version"), str) and artifact["version"] and
                SHA.fullmatch(artifact.get("artifactId", "")),
                "CPA artifact manifest is missing or invalid")
    paths = {name: lay["binRoot"] + binary_filename(binary, value.get("platform")) for name, binary in BINARIES[role]}
    paths["web"] = lay["webManifest"]
    for item in components:
        require(item.get("path") == paths[item["name"]], "provenance component path mismatch")
        require(isinstance(item.get("path"), str) and SHA.fullmatch(item.get("sha256", "")) and
                digest(read_file(item["path"])) == item["sha256"], "provenance component hash mismatch")
        if item["name"] == "cpa":
            artifact = json.loads(read_file(lay["artifact"]))
            require(artifact.get("schemaVersion") == 1 and artifact.get("engine") == "cpa" and
                    artifact.get("version") == item.get("version") and artifact.get("artifactId") == item["sha256"],
                    "CPA provenance differs from verified artifact")
            if cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED:
                require(artifact.get("sourceType") == CPA_SOURCE_TYPE_CUSTOM_PINNED,
                        "custom-pinned CPA artifact manifest must declare sourceType=custom-pinned")
                art_repo = validate_custom_cpa_repo(artifact.get("sourceRepo", ""))
                art_commit = artifact.get("sourceCommit")
                require(isinstance(art_commit, str) and COMMIT_RE.fullmatch(art_commit) is not None,
                        "custom-pinned CPA artifact manifest requires 40-hex sourceCommit")
                art_caps = artifact.get("requiredCapabilities")
                require(isinstance(art_caps, list) and set(CUSTOM_REQUIRED_CAPABILITIES) <= set(art_caps),
                        "custom-pinned CPA artifact manifest missing required extension capabilities")
                require(item.get("source") == CUSTOM_PINNED_CPA_SOURCE and
                        item.get("sourceType") == CPA_SOURCE_TYPE_CUSTOM_PINNED and
                        item.get("sourceRepo") == art_repo and
                        item.get("sourceCommit") == art_commit and
                        "release" not in item,
                        "custom-pinned CPA provenance differs from verified custom artifact")
                require(isinstance(item.get("requiredCapabilities"), list) and
                        set(CUSTOM_REQUIRED_CAPABILITIES) <= set(item["requiredCapabilities"]),
                        "custom-pinned CPA provenance missing required extension capabilities")
                if parsed_allowlist is not None:
                    require(art_repo in parsed_allowlist["allowedRepositories"],
                            "custom-pinned CPA sourceRepo is not in allowlist: " + art_repo)
                    require(art_commit == parsed_allowlist["sourceCommit"],
                            "custom-pinned CPA sourceCommit differs from allowlist")
                    require(item.get("version") == parsed_allowlist["version"],
                            "custom-pinned CPA version differs from allowlist")
                    plat_allow = parsed_allowlist["platforms"][value["platform"]]
                    require(item["sha256"] == plat_allow["artifactId"],
                            "custom-pinned CPA binary digest differs from allowlist for " + value["platform"])
                    actual_cpa_license = digest(read_file(lay["licenseRoot"] + "cli-proxy-api/LICENSE"))
                    require(actual_cpa_license == "sha256:" + plat_allow["licenseSha256"],
                            "custom-pinned CPA LICENSE digest differs from allowlist for " + value["platform"])
            elif allow_unpinned:
                require(item.get("source") == UNPINNED_CPA_SOURCE and "release" not in item,
                        "unpinned CPA provenance must not claim an official release")
            else:
                require(artifact.get("sourceType", CPA_SOURCE_TYPE_OFFICIAL) == CPA_SOURCE_TYPE_OFFICIAL,
                        "official CPA provenance validator rejects custom-pinned artifact manifest")
                require(item.get("source") == CPA_SOURCE and
                        item.get("sourceType", CPA_SOURCE_TYPE_OFFICIAL) == CPA_SOURCE_TYPE_OFFICIAL and
                        "sourceCommit" not in item and
                        item.get("release") == CPA_SOURCE + "/releases/tag/v" + item["version"],
                        "CPA provenance differs from verified artifact")
        else:
            require(item.get("source") == SOURCE and item.get("sourceCommit") == commit and
                    item.get("version") == version, "component source claim mismatch")
        if item["name"] in BINARY_MODULES:
            require(item.get("module") == "github.com/seakee/cpa-manager-plus/" + BINARY_MODULES[item["name"]],
                    "component Go module identity mismatch")
    try:
        base_abi_bytes = read_file(lay["baseAbi"])
    except (KeyError, FileNotFoundError):
        if require_base_abi:
            raise ValueError("missing base-abi.json: " + lay["baseAbi"])
        base_abi_bytes = None
    if base_abi_bytes is not None:
        validate_base_abi(json.loads(base_abi_bytes), role, expected_platform=value.get("platform"))


def build(root, role, version, commit, platform, source_inventory, cpa_official=True, cpa_bundled=True,
          cpa_source_type=CPA_SOURCE_TYPE_OFFICIAL, cpa_source_repo=None, cpa_source_commit=None, cpa_allowlist=None):
    lay = layout(role)
    target = ROLE_TARGET[role]
    identity(version, commit)
    require(cpa_source_type in (CPA_SOURCE_TYPE_OFFICIAL, CPA_SOURCE_TYPE_CUSTOM_PINNED),
            "unsupported cpa_source_type: " + str(cpa_source_type))
    if not cpa_official and role != "native":
        raise ValueError("only the Native package can carry unpinned CPA evidence")
    if not cpa_bundled and role != "cpamp":
        raise ValueError("only the cpamp image role can omit bundled CPA")
    if cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED:
        require(cpa_official, "custom-pinned CPA evidence cannot be unpinned")
        require(role == "cpamp" and cpa_bundled, "custom-pinned CPA evidence requires cpamp image role with bundled CPA")
    else:
        require(cpa_source_repo is None and cpa_source_commit is None and cpa_allowlist is None,
                "custom CPA source flags require cpa_source_type=custom-pinned")
    status = VERIFIED_STATUS if cpa_official else UNPINNED_STATUS
    def read_file(path):
        return (root / path.lstrip("/")).read_bytes()
    components = {}
    for name in COMPONENTS[role]:
        raw = read_file(notice_path(name, "inventory.json", target))
        components[name] = {"inventorySHA256": digest(raw), "inventory": json.loads(raw)}
    source_path = root / lay["sourceInventory"].lstrip("/")
    source_path.parent.mkdir(parents=True, exist_ok=True)
    source_path.write_bytes(source_inventory.read_bytes())
    inventory = {"schemaVersion": 1, "status": status, "role": role,
                 "scope": ("Original Go/Web notices and Debian copyright files fail closed; Alpine base "
                           "packages record APK SPDX expressions plus available packaged originals; "
                           "not legal approval"),
                 "licenseCoverage": license_coverage(components),
                 "sourceInventorySHA256": digest(source_path.read_bytes()), "components": components}
    validate_inventory(inventory, role, read_file, allow_unpinned=not cpa_official, cpa_bundled=cpa_bundled)
    (root / lay["inventory"].lstrip("/")).write_bytes(encoded(inventory))
    items = []
    for name, binary in BINARIES[role]:
        if name == "cpa" and not cpa_bundled:
            continue
        path = lay["binRoot"] + binary_filename(binary, platform)
        item = {"name": name, "path": path, "sha256": digest(read_file(path))}
        if name == "cpa":
            artifact = json.loads(read_file(lay["artifact"]))
            if cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED:
                require(artifact.get("sourceType") == CPA_SOURCE_TYPE_CUSTOM_PINNED,
                        "custom-pinned CPA artifact manifest must declare sourceType=custom-pinned")
                art_repo = validate_custom_cpa_repo(artifact.get("sourceRepo", ""))
                art_commit = artifact.get("sourceCommit")
                require(isinstance(art_commit, str) and COMMIT_RE.fullmatch(art_commit) is not None,
                        "custom-pinned CPA artifact manifest requires 40-hex sourceCommit")
                if cpa_source_repo is not None:
                    require(validate_custom_cpa_repo(cpa_source_repo) == art_repo,
                            "CPA custom sourceRepo differs from cpa-artifact.json")
                if cpa_source_commit is not None:
                    require(COMMIT_RE.fullmatch(cpa_source_commit) is not None and cpa_source_commit == art_commit,
                            "CPA custom sourceCommit differs from cpa-artifact.json")
                art_caps = artifact.get("requiredCapabilities")
                require(isinstance(art_caps, list) and set(CUSTOM_REQUIRED_CAPABILITIES) <= set(art_caps),
                        "custom-pinned CPA artifact manifest missing required extension capabilities")
                item.update(
                    version=artifact["version"],
                    source=CUSTOM_PINNED_CPA_SOURCE,
                    sourceType=CPA_SOURCE_TYPE_CUSTOM_PINNED,
                    sourceRepo=art_repo,
                    sourceCommit=art_commit,
                    requiredCapabilities=list(CUSTOM_REQUIRED_CAPABILITIES),
                )
            elif cpa_official:
                item.update(version=artifact["version"], source=CPA_SOURCE,
                            release=CPA_SOURCE + "/releases/tag/v" + artifact["version"])
            else:
                # Local build: never claim the official release.
                item.update(version=artifact["version"], source=UNPINNED_CPA_SOURCE)
        else:
            item.update(version=version, source=SOURCE, sourceCommit=commit,
                        module="github.com/seakee/cpa-manager-plus/" + BINARY_MODULES[name])
        items.append(item)
    if "web" in PROVENANCE_COMPONENTS[role]:
        path = lay["webManifest"]
        items.append({"name": "web", "path": path, "sha256": digest(read_file(path)),
                      "version": version, "source": SOURCE, "sourceCommit": commit})
    base_abi = {
        "schema_version": 1,
        "base_epoch": BASE_ABI_EPOCH,
        "platform": platform,
    }
    validate_base_abi(base_abi, role, expected_platform=platform)
    base_abi_path = root / lay["baseAbi"].lstrip("/")
    base_abi_path.parent.mkdir(parents=True, exist_ok=True)
    if base_abi_path.exists():
        base_abi_path.chmod(0o644)
    base_abi_path.write_bytes(encoded(base_abi))
    base_abi_path.chmod(0o444)
    provenance = {"schemaVersion": 1, "role": role, "version": version, "sourceCommit": commit,
                  "source": SOURCE, "platform": platform, "components": items,
                  "licenseCoverage": inventory["licenseCoverage"],
                  "licenseInventorySHA256": digest(read_file(lay["inventory"]))}
    if role == "native":
        provenance["status"] = status
    if not cpa_bundled:
        provenance["cpaBundled"] = False
    if cpa_source_type == CPA_SOURCE_TYPE_CUSTOM_PINNED:
        provenance["cpaSourceType"] = CPA_SOURCE_TYPE_CUSTOM_PINNED
        provenance["bundleFlavor"] = CUSTOM_BUNDLE_FLAVOR
    validate_provenance(provenance, role, version, commit, read_file,
                        allow_unpinned=not cpa_official, cpa_bundled=cpa_bundled,
                        require_base_abi=True, cpa_source_type=cpa_source_type,
                        cpa_allowlist=cpa_allowlist)
    prov_path = root / lay["provenance"].lstrip("/")
    if prov_path.exists():
        prov_path.chmod(0o644)
    prov_path.write_bytes(encoded(provenance))
    return provenance

def _safe_dir_reader(root, prefix=""):
    root_resolved = Path(root).resolve()
    prefix_parts = PurePosixPath(prefix).parts if prefix else ()
    require(all(part not in ("", ".", "..") for part in prefix_parts),
            "unsafe slot prefix: " + str(prefix))
    def read_file(rel_path):
        require(isinstance(rel_path, str) and rel_path, "unsafe slot path: " + str(rel_path))
        normalized = rel_path.lstrip("/")
        parts = PurePosixPath(normalized).parts
        require(parts and all(part not in ("", ".", "..") for part in parts) and "\\" not in normalized,
                "unsafe slot path: " + rel_path)
        current = root_resolved
        for part in (*prefix_parts, *parts):
            current = current / part
            require(not current.is_symlink(), "symlink not allowed in slot path: " + rel_path)
        require(current.is_relative_to(root_resolved), "slot path escapes root: " + rel_path)
        resolved = current.resolve()
        require(resolved.is_relative_to(root_resolved), "slot path escapes root: " + rel_path)
        require(resolved.is_file(), "missing slot file: " + rel_path)
        return resolved.read_bytes()
    return read_file


def validate_slot_directory(root, expected_source=None, allow_unpinned=False, allow_cpamp_role=False):
    root_path = Path(root)
    if (root_path / "usr/local/share/cpamp/release/third-party-inventory.txt").is_file():
        prefix = "usr/local"
    elif (root_path / "share/cpamp/release/third-party-inventory.txt").is_file():
        prefix = ""
    else:
        raise ValueError("missing share/cpamp/release/third-party-inventory.txt in slot root")
    read_rel = _safe_dir_reader(root_path, prefix)
    inventory = json.loads(read_rel("share/cpamp/release/third-party-inventory.txt"))
    role = inventory.get("role")
    if role == "native":
        validate_inventory(
            inventory, "native", read_rel,
            expected_source=expected_source, allow_unpinned=allow_unpinned,
            require_cpa_license=False,
        )
    elif role == "cpamp" and allow_cpamp_role and prefix == "usr/local":
        read_img = _safe_dir_reader(root_path, "")
        validate_inventory(
            inventory, "cpamp", read_img,
            expected_source=expected_source, allow_unpinned=allow_unpinned,
            cpa_bundled=False, require_cpa_license=False,
        )
    else:
        raise ValueError("unexpected slot third-party inventory role: " + str(role))
    return inventory


def validate_slot_archive(archive_path, expected_source=None, allow_unpinned=False):
    files = {}
    with tarfile.open(archive_path, "r:gz") as tf:
        for member in tf.getmembers():
            raw_name = member.name
            require(isinstance(raw_name, str) and raw_name,
                    "unsafe slot archive member path: " + str(raw_name))
            clean_name = raw_name[:-1] if member.isdir() and raw_name.endswith("/") else raw_name
            require(
                not clean_name.startswith("/")
                and not clean_name.startswith("./")
                and "\\" not in clean_name
                and clean_name not in (".", ".."),
                "unsafe slot archive member path: " + raw_name,
            )
            parts = clean_name.split("/")
            require(parts and all(part not in ("", ".", "..") for part in parts),
                    "unsafe slot archive member path: " + raw_name)
            if member.isdir():
                continue
            require(member.isreg(), "slot archive contains non-regular member: " + raw_name)
            require(clean_name not in files, "duplicate slot archive member: " + clean_name)
            extracted = tf.extractfile(member)
            require(extracted is not None, "unreadable slot archive member: " + clean_name)
            files[clean_name] = extracted.read()
    def read_member(rel_path):
        key = rel_path.lstrip("/")
        if key not in files:
            raise ValueError("missing slot archive member: " + key)
        return files[key]
    inventory = json.loads(read_member("share/cpamp/release/third-party-inventory.txt"))
    require(inventory.get("role") == "native",
            "slot archive third-party inventory role must be native, got: " + str(inventory.get("role")))
    validate_inventory(
        inventory, "native", read_member,
        expected_source=expected_source, allow_unpinned=allow_unpinned,
        require_cpa_license=False,
    )
    return inventory


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--validate-slot-dir", type=Path)
    parser.add_argument("--validate-slot-archive", type=Path)
    parser.add_argument("--expected-source", type=Path)
    parser.add_argument("--allow-unpinned", action="store_true")
    parser.add_argument("--allow-cpamp-role", action="store_true")
    parser.add_argument("--root", type=Path)
    parser.add_argument("--role", choices=tuple(COMPONENTS))
    parser.add_argument("--version")
    parser.add_argument("--source-commit")
    parser.add_argument("--platform")
    parser.add_argument("--source-inventory", type=Path)
    parser.add_argument("--cpa-unpinned", action="store_true",
                        help="Native only: label evidence as local, never as the official CPA release")
    parser.add_argument("--without-cpa", action="store_true",
                        help="cpamp role only: slim target without bundled cli-proxy-api binary")
    parser.add_argument("--cpa-source-type",
                        choices=(CPA_SOURCE_TYPE_OFFICIAL, CPA_SOURCE_TYPE_CUSTOM_PINNED),
                        default=CPA_SOURCE_TYPE_OFFICIAL,
                        help="CPA provenance source type (official or custom-pinned)")
    parser.add_argument("--cpa-source-repo",
                        help="Custom-pinned only: canonical fork repository URL (https://github.com/<owner>/<repo>)")
    parser.add_argument("--cpa-source-commit",
                        help="Custom-pinned only: 40-hex commit SHA of the paired custom CPA source")
    parser.add_argument("--cpa-allowlist", type=Path,
                        help="Custom-pinned only: JSON allowlist or Layer 1 input lock manifest path")
    args = parser.parse_args()
    if args.validate_slot_dir is not None or args.validate_slot_archive is not None:
        try:
            require(not (args.validate_slot_dir is not None and args.validate_slot_archive is not None),
                    "specify only one of --validate-slot-dir or --validate-slot-archive")
            expected_bytes = args.expected_source.read_bytes() if args.expected_source is not None else None
            if args.validate_slot_dir is not None:
                validate_slot_directory(
                    args.validate_slot_dir,
                    expected_source=expected_bytes,
                    allow_unpinned=args.allow_unpinned,
                    allow_cpamp_role=args.allow_cpamp_role,
                )
            else:
                validate_slot_archive(
                    args.validate_slot_archive,
                    expected_source=expected_bytes,
                    allow_unpinned=args.allow_unpinned,
                )
        except (ValueError, OSError, KeyError, TypeError, tarfile.TarError) as exc:
            raise SystemExit("STOP: invalid slot license evidence: " + str(exc)) from exc
        return
    missing = [flag for flag, val in (
        ("--root", args.root), ("--role", args.role), ("--version", args.version),
        ("--source-commit", args.source_commit), ("--platform", args.platform),
        ("--source-inventory", args.source_inventory),
    ) if val is None]
    if missing:
        parser.error("the following arguments are required: " + ", ".join(missing))
    try:
        if args.cpa_unpinned and args.role != "native":
            raise ValueError("--cpa-unpinned is only valid for the Native role")
        if args.without_cpa and args.role != "cpamp":
            raise ValueError("--without-cpa is only valid for the cpamp role")
        allowlist_obj = json.loads(args.cpa_allowlist.read_bytes()) if args.cpa_allowlist is not None else None
        build(args.root, args.role, args.version, args.source_commit, args.platform,
              args.source_inventory, cpa_official=not args.cpa_unpinned,
              cpa_bundled=not args.without_cpa, cpa_source_type=args.cpa_source_type,
              cpa_source_repo=args.cpa_source_repo, cpa_source_commit=args.cpa_source_commit,
              cpa_allowlist=allowlist_obj)
    except (ValueError, OSError, KeyError, TypeError) as exc:
        # Keep the published image diagnostic prefix stable; only the Native
        # package uses the generalized wording.
        label = ("invalid image evidence" if ROLE_TARGET[args.role] == "image"
                 else "invalid provenance evidence")
        raise SystemExit("STOP: " + label + ": " + str(exc)) from exc


if __name__ == "__main__":
    main()
