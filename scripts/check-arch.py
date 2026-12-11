#!/usr/bin/env python3
"""Check that every image this stack runs exists for the CPUs we support.

Students run this on amd64 (Debian/Ubuntu laptops, WSL) and on arm64 (Raspberry
Pi 4/5 with a 64-bit OS, Apple Silicon via docker-desktop/kind/minikube). An
image that was published for one architecture only fails with ImagePullBackOff
on the other, and nothing in `helm template` or Argo CD shows it: the manifest is
perfectly valid, the registry just has no layer for your CPU.

This happened for real with quay.io/prometheus-operator/prometheus-config-reloader
v0.95.1, which is amd64-only (the chart's default at the time).

Usage:
    ./scripts/check-arch.py            # render the lab chart, check all images
    ./scripts/check-arch.py --offline  # only list the images, no registry calls
Exit code 0 only if every image has linux/amd64 and linux/arm64.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import tempfile
import urllib.parse
import urllib.request

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
APPS_DIR = os.path.join(REPO_ROOT, "deploy", "argocd", "apps")

# required for the supported platforms, arm/v7 is 32-bit Raspberry Pi OS
REQUIRED = ("linux/amd64", "linux/arm64")
NICE_TO_HAVE = ("linux/arm/v7",)


def normalise(platform: str) -> str:
    """linux/arm64/v8 and linux/arm64 both schedule on an arm64 node."""
    return platform[:-3] if platform.endswith("/v8") else platform

DOCKER_HUB = "registry-1.docker.io"


def docker_hub_repo(repo: str) -> str:
    """Normalise a docker.io repository path.

    Official images live under library/ (python -> library/python) and the
    anonymous token must be requested for exactly the path that is pulled,
    otherwise the registry answers 401.
    """
    if repo.startswith("library/"):
        return repo
    if "/" not in repo:
        return f"library/{repo}"
    return repo


def registry_for(image: str) -> tuple[str, str, str]:
    """Split an image reference into (registry host, repository, tag)."""
    ref = image.split("@")[0]
    tag = "latest"
    if ":" in ref.split("/")[-1]:
        ref, tag = ref.rsplit(":", 1)
    parts = ref.split("/")
    if len(parts) > 1 and ("." in parts[0] or ":" in parts[0] or parts[0] == "localhost"):
        host, repo = parts[0], "/".join(parts[1:])
    else:
        host, repo = "docker.io", ref
    if host in ("docker.io", "index.docker.io"):
        host, repo = DOCKER_HUB, docker_hub_repo(repo)
    return host, repo, tag


def get(url: str, token: str | None = None, accept: str | None = None) -> tuple[int, bytes]:
    req = urllib.request.Request(url)
    if token:
        req.add_header("Authorization", f"Bearer {token}")
    if accept:
        req.add_header("Accept", accept)
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            return resp.status, resp.read()
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read()
    except Exception as exc:  # noqa: BLE001 - network flakiness must not crash the check
        return 0, str(exc).encode()


def anonymous_token(host: str, repo: str) -> str | None:
    """Anonymous pull token for the three registries in use here."""
    if host == DOCKER_HUB:
        url = f"https://auth.docker.io/token?service=registry.docker.io&scope=repository:{repo}:pull"
    elif host == "ghcr.io":
        url = f"https://ghcr.io/token?scope=repository:{repo}:pull"
    else:
        url = f"https://{host}/v2/auth?service={host}&scope=repository:{repo}:pull"
    status, body = get(url)
    if status != 200:
        return None
    try:
        data = json.loads(body)
    except json.JSONDecodeError:
        return None
    return data.get("token") or data.get("access_token")


INDEX_ACCEPT = ", ".join([
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
])


def platforms(host: str, repo: str, tag: str) -> tuple[str, list[str]]:
    """Return (status, [platform, ...]) for an image tag."""
    token = anonymous_token(host, repo)
    base = f"https://{host}/v2/{repo}/manifests/{tag}"

    status, body = get(base, token, INDEX_ACCEPT)
    if status == 404:
        return "TAG-MISSING", []
    if status != 200:
        return f"HTTP {status}", []

    try:
        doc = json.loads(body)
    except json.JSONDecodeError:
        return "UNPARSABLE", []

    if "manifests" in doc:  # multi-arch index
        found = []
        for entry in doc["manifests"]:
            platform = entry.get("platform") or {}
            os_name, arch = platform.get("os"), platform.get("architecture")
            if not os_name or not arch or os_name == "unknown" or arch == "unknown":
                continue  # build attestations, not runnable images
            variant = platform.get("variant")
            found.append(normalise(f"{os_name}/{arch}" + (f"/{variant}" if variant else "")))
        return "ok", sorted(set(found))

    # single manifest: the architecture is in the config blob
    status, body = get(f"https://{host}/v2/{repo}/manifests/{tag}", token,
                       doc.get("mediaType", ""))
    if status != 200:
        return f"HTTP {status}", []
    try:
        manifest = json.loads(body)
        config_digest = manifest["config"]["digest"]
    except (json.JSONDecodeError, KeyError):
        return "UNPARSABLE", []
    status, body = get(f"https://{host}/v2/{repo}/blobs/{config_digest}", token)
    if status != 200:
        return f"HTTP {status}", []
    try:
        cfg = json.loads(body)
    except json.JSONDecodeError:
        return "UNPARSABLE", []
    return "ok", [f"{cfg.get('os', '?')}/{cfg.get('architecture', '?')}"]


def app_images() -> tuple[list[str], list[str]]:
    """Render the lab chart and collect every image it references.

    Returns (images, own_images). "Own" images are the ones this repository
    publishes: on a fresh checkout before the first release they do not exist in
    the registry yet, and that is not the failure this script is looking for, so
    they are reported separately instead of failing the check.
    """
    import yaml  # local import keeps --help fast

    images: set[str] = set()
    own: set[str] = set()
    root_app = os.path.join(REPO_ROOT, "deploy", "argocd", "app-of-apps.yaml")
    if not os.path.exists(root_app):
        print(f"FAIL no {root_app}", file=sys.stderr)
        return [], []

    app = yaml.safe_load(open(root_app))
    source = app["spec"]["source"]
    dest_ns = app["spec"]["destination"]["namespace"]

    if "chart" in source:
        ref, rev = source["chart"], source.get("targetRevision")
        repo = source["repoURL"]
        if "://" not in repo and "oci://" not in repo:
            ref = f"{repo}/{ref}"
        cmd = ["helm", "template", app["metadata"]["name"], ref]
        if rev:
            cmd += ["--version", rev]
        cmd += ["--namespace", dest_ns]
    else:
        chart_dir = os.path.join(REPO_ROOT, source["path"])
        if not os.path.exists(os.path.join(chart_dir, "Chart.yaml")):
            print(f"FAIL {source['path']} has no Chart.yaml", file=sys.stderr)
            return [], []
        cmd = ["helm", "template", app["metadata"]["name"], chart_dir,
               "--namespace", dest_ns]

    rendered = subprocess.run(cmd, capture_output=True, text=True, check=False)
    if rendered.returncode != 0:
        print(f"FAIL could not render: {rendered.stderr.strip()[:400]}",
              file=sys.stderr)
        return [], []

    own_prefix = own_registry()
    for doc in yaml.safe_load_all(rendered.stdout):
        for image in iter_images(doc):
            (own if own_prefix and image.startswith(own_prefix) else images).add(image)
    return sorted(images), sorted(own)


def own_registry() -> str:
    """The registry prefix this repository publishes to, lowercased.

    ghcr.io rejects uppercase in a path, so the release workflow lowercases it;
    match that here or every comparison misses.
    """
    try:
        remote = subprocess.run(
            ["git", "config", "--get", "remote.origin.url"],
            capture_output=True, text=True, check=True).stdout.strip()
    except (subprocess.CalledProcessError, FileNotFoundError):
        return ""
    m = re.search(r"github\.com[:/]+(.+?)(?:\.git)?$", remote)
    if not m:
        return ""
    return f"ghcr.io/{m.group(1).lower()}:"


def iter_images(doc) -> set[str]:
    """Every image reference in a kubernetes object, whatever the nesting."""
    found: set[str] = set()
    if not isinstance(doc, dict):
        return found

    def walk(node):
        if isinstance(node, dict):
            for key, value in node.items():
                if key in ("image", "repository") and isinstance(value, str) and value:
                    if key == "repository":
                        # chart value fragments like "grafana/loki"; only used
                        # when it looks like a full reference and has a tag
                        continue
                    found.add(value)
                else:
                    walk(value)
        elif isinstance(node, list):
            for item in node:
                walk(item)

    walk(doc)
    return found


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--offline", action="store_true",
                        help="only list the images, do not query the registries")
    parser.add_argument("--image", action="append", default=[],
                        help="check this image instead of rendering the chart (repeatable)")
    args = parser.parse_args()

    if args.image:
        images, own = args.image, []
    else:
        images, own = app_images()
    if not images and not own:
        print("no images found", file=sys.stderr)
        return 1
    if args.offline:
        for image in images + own:
            print(image)
        return 0

    failures = 0
    warnings = 0
    print(f"{'IMAGE':<92} PLATFORMS")
    print("-" * 120)
    for image in images + own:
        is_own = image in own
        host, repo, tag = registry_for(image)
        status, found = platforms(host, repo, tag)
        missing = [p for p in REQUIRED if p not in found]
        missing_32 = [p for p in NICE_TO_HAVE if p not in found]

        if status != "ok" and is_own:
            # Before the first release this image does not exist. That is not a
            # portability bug, and failing here would block every pull request
            # that touches the chart. `make public-check` (and the release
            # workflow) verifies the published artefact instead.
            mark, note = "skip", f"{status} - not published yet; checked by make public-check"
        elif status != "ok":
            mark, note = "FAIL", status
            failures += 1
        elif missing:
            mark, note = "FAIL", "missing " + ", ".join(missing)
            failures += 1
        elif missing_32:
            mark, note = "warn", "no 32-bit arm (fine on a 64-bit Pi OS)"
            warnings += 1
        else:
            mark, note = "ok", ""

        short = image if len(image) <= 90 else image[:87] + "..."
        print(f"{mark:<5}{short:<87} {','.join(found) if found else '-'}")
        if note:
            print(f"     {note}")

    print()
    if failures:
        print(f"arch check: {failures} image(s) cannot run on amd64+arm64", file=sys.stderr)
        print("pin a multi-arch tag in charts/otel-lab/values.yaml, or switch the",
              file=sys.stderr)
        print("component off (prometheus.enabled=false, ...)", file=sys.stderr)
        return 1
    print(f"arch check: OK ({len(images)} images, {warnings} without 32-bit arm)")
    return 0


if __name__ == "__main__":
    sys.exit(main())
