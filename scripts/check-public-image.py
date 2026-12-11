#!/usr/bin/env python3
"""Assert that the course image can be pulled *without credentials*.

Students run the lab on machines with no GitHub account and no `docker login`.
A GHCR package is private by default on its first push, so an image that works
in CI (where authentication is implicit) can still fail for every student with
`ImagePullBackOff: unauthorized`. That is not detectable from a manifest or a
successful push, so it is checked here by asking the registry the same way an
anonymous kubelet would.

Usage:
    ./scripts/check-public-image.py ghcr.io/stafel/rudis-stein:0.1.0
    ./scripts/check-public-image.py --tag 0.1.0          # owner/repo from git

Exit code 0 only if the reference resolves anonymously to a manifest list that
covers linux/amd64 and linux/arm64.
"""
from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request

REQUIRED = ("linux/amd64", "linux/arm64")

INDEX_ACCEPT = ", ".join([
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.v2+json",
])


def normalise(platform: str) -> str:
    """linux/arm64/v8 and linux/arm64 both schedule on an arm64 node."""
    return platform[:-3] if platform.endswith("/v8") else platform


def split_reference(image: str) -> tuple[str, str, str]:
    """Split registry/owner/repo:tag into (host, repository, tag)."""
    ref = image.split("@")[0]
    tag = "latest"
    if ":" in ref.split("/")[-1]:
        ref, tag = ref.rsplit(":", 1)
    parts = ref.split("/")
    if len(parts) > 1 and ("." in parts[0] or ":" in parts[0] or parts[0] == "localhost"):
        return parts[0], "/".join(parts[1:]), tag
    return "docker.io", ref, tag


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
    except Exception as exc:  # noqa: BLE001 - network flakiness is a check failure
        return 0, str(exc).encode()


def anonymous_token(host: str, repo: str) -> str | None:
    """Request a pull token with no credentials, like an anonymous kubelet."""
    if host == "ghcr.io":
        url = f"https://ghcr.io/token?scope=repository:{repo}:pull&service=ghcr.io"
    elif host in ("docker.io", "index.docker.io"):
        url = f"https://auth.docker.io/token?service=registry.docker.io&scope=repository:{repo}:pull"
    else:
        url = f"https://{host}/v2/auth?service={host}&scope=repository:{repo}:pull"
    status, body = get(url)
    if status != 200:
        return None
    try:
        data = json.loads(body)
    except json.JSONDecodeError:
        return None
    token = data.get("token") or data.get("access_token")
    # An empty token means the registry granted *no* access: that is a private
    # (or nonexistent) package, which is exactly what this check is for.
    return token or None


def repo_from_git() -> str | None:
    """owner/repo of this working copy, as 'owner/repo'."""
    try:
        remote = subprocess.run(
            ["git", "config", "--get", "remote.origin.url"],
            capture_output=True, text=True, check=True).stdout.strip()
    except (subprocess.CalledProcessError, FileNotFoundError):
        return None
    m = re.search(r"github\.com[:/]+(.+?)(?:\.git)?$", remote)
    return m.group(1).lower() if m else None


def main() -> int:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("image", nargs="?",
                        help="full reference, e.g. ghcr.io/stafel/rudis-stein:0.1.0")
    parser.add_argument("--tag", default="0.1.0", help="tag to use with --owner/repo detection")
    parser.add_argument("--registry", default="ghcr.io")
    args = parser.parse_args()

    image = args.image
    if not image:
        repo = repo_from_git()
        if not repo:
            print("no image given and no github remote to infer one from", file=sys.stderr)
            return 2
        image = f"{args.registry}/{repo}:{args.tag}"

    host, repository, tag = split_reference(image)
    print(f"checking anonymous pull of {image}")
    print(f"  registry:   {host}")
    print(f"  repository: {repository}")
    print(f"  tag:        {tag}")

    token = anonymous_token(host, repository)
    if not token:
        print("\nFAIL no anonymous pull token: the package is private or does not exist.",
              file=sys.stderr)
        print("     A student's kubelet pulls without credentials, so this would be",
              file=sys.stderr)
        print("     ImagePullBackOff for everyone. Make the package public:", file=sys.stderr)
        print(f"       https://github.com/users/{repository.split('/')[0]}/packages/container/"
              f"{repository.split('/')[-1]}/settings", file=sys.stderr)
        print("     or, with a token that has packages:write,", file=sys.stderr)
        print(f"       gh api --method PATCH "
              f"/user/packages/container/{repository.split('/')[-1]} -f visibility=public",
              file=sys.stderr)
        return 1

    status, body = get(f"https://{host}/v2/{repository}/manifests/{tag}", token, INDEX_ACCEPT)
    if status == 404:
        print(f"\nFAIL tag {tag} does not exist in {repository}", file=sys.stderr)
        return 1
    if status != 200:
        print(f"\nFAIL manifest request returned HTTP {status}: {body[:200]!r}", file=sys.stderr)
        return 1

    try:
        doc = json.loads(body)
    except json.JSONDecodeError:
        print("\nFAIL manifest is not json", file=sys.stderr)
        return 1

    if "manifests" not in doc:
        print(f"\nFAIL {image} is a single-platform manifest, not a manifest list.")
        print("     A multi-arch node would have to match the build host exactly.", file=sys.stderr)
        return 1

    found = []
    for entry in doc["manifests"]:
        platform = entry.get("platform") or {}
        os_name, arch = platform.get("os"), platform.get("architecture")
        if not os_name or not arch or os_name == "unknown" or arch == "unknown":
            continue  # attestations, not runnable images
        variant = platform.get("variant")
        found.append(normalise(f"{os_name}/{arch}" + (f"/{variant}" if variant else "")))
    found = sorted(set(found))

    print(f"  platforms:  {', '.join(found) or '-'}")
    missing = [p for p in REQUIRED if p not in found]
    if missing:
        print(f"\nFAIL manifest list is missing {', '.join(missing)}", file=sys.stderr)
        return 1

    print("\nOK   anonymous pull works and covers linux/amd64 + linux/arm64")
    return 0


if __name__ == "__main__":
    sys.exit(main())
