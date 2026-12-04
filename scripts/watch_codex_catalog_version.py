"""Track Codex catalog client version drift in clawogre/flashclaw."""

import json
import os
import re
import sys
from pathlib import Path
from urllib.error import URLError
from urllib.request import HTTPRedirectHandler, Request, build_opener

CATALOG = Path("internal/model/codex/catalog.go")
LATEST = "/repos/openai/codex/releases/latest"
ISSUES = "/repos/clawogre/flashclaw/issues"
RELEASE_URL = "https://github.com/openai/codex/releases/tag/rust-v"
VERSION = r"(?:0|[1-9][0-9]{0,8})(?:\.(?:0|[1-9][0-9]{0,8})){2}"
# Preserve these markers so existing tracking issues can be reused after the repository move.
MARKER = "<!-- boredbot/flashclaw:watch-codex-catalog-version:v1 -->"
END_MARKER = "<!-- /boredbot/flashclaw:watch-codex-catalog-version:v1 -->"
BOT = "github-actions[bot]"
MAX_RESPONSE_BYTES = 32 << 20


class WatchError(Exception):
    pass


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def request_json(method, path, *, token=None, payload=None):
    headers = {
        "Accept": "application/vnd.github+json",
        "User-Agent": "flashclaw-catalog-version-watcher",
    }
    if token:
        headers["Authorization"] = f"Bearer {token}"
    data = None
    if payload is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(payload).encode()
    request = Request("https://api.github.com" + path, data, headers, method=method)
    try:
        with build_opener(NoRedirect()).open(request, timeout=20) as response:
            raw = response.read(MAX_RESPONSE_BYTES + 1)
        if len(raw) > MAX_RESPONSE_BYTES:
            raise WatchError(f"{method} {path}: GitHub response exceeded size limit")
        return json.loads(raw)
    except (ValueError, URLError, OSError, RecursionError) as error:
        raise WatchError(f"{method} {path}: {error}") from error


def read_catalog_version(path):
    try:
        source = path.read_text(encoding="utf-8")
    except (OSError, UnicodeError) as error:
        raise WatchError(f"read {path}: {error}") from error
    assignments = re.findall(
        r"^[ \t]*(?:const[ \t]+)?catalogClientVersion\b([^\r\n]*)",
        source,
        re.MULTILINE,
    )
    if len(assignments) == 1:
        match = re.fullmatch(
            rf'[ \t]*=[ \t]*"({VERSION})"[ \t]*(?://.*)?', assignments[0]
        )
        if match:
            return match[1]
    raise WatchError(f"cannot parse catalogClientVersion in {path}")


def stable_version(release):
    if not isinstance(release, dict):
        raise WatchError("latest Codex release is not a JSON object")
    if release.get("draft") is not False or release.get("prerelease") is not False:
        raise WatchError("latest Codex release is not a confirmed stable release")
    tag = release.get("tag_name")
    match = re.fullmatch(rf"rust-v({VERSION})", tag) if isinstance(tag, str) else None
    if not match:
        raise WatchError("cannot parse latest Codex release tag as rust-vMAJOR.MINOR.PATCH")
    return match[1]


def version_block(current, latest):
    return (
        f"{MARKER}\n"
        f"- FlashClaw catalog client version: `{current}`\n"
        f"- Latest stable Codex release: [`rust-v{latest}`]({RELEASE_URL}{latest})\n"
        f"{END_MARKER}"
    )


def tracking_issues(api, token):
    matches = []
    page = 1
    while True:
        query = f"?state=open&sort=created&direction=asc&per_page=100&page={page}"
        issues = api("GET", ISSUES + query, token=token)
        if not isinstance(issues, list) or len(issues) > 100:
            raise WatchError("invalid GitHub Issues list")
        for issue in issues:
            if not isinstance(issue, dict):
                raise WatchError("invalid GitHub Issues list entry")
            if "pull_request" in issue:
                continue
            user = issue.get("user")
            body = issue.get("body")
            if (
                isinstance(user, dict)
                and user.get("login") == BOT
                and isinstance(body, str)
                and MARKER in body.splitlines()
            ):
                if (
                    issue.get("state") != "open"
                    or type(issue.get("number")) is not int
                    or issue["number"] < 1
                ):
                    raise WatchError("invalid catalog tracking Issue identity")
                matches.append(issue)
        if len(issues) < 100:
            return matches
        page += 1


def updated_body(body, current, latest):
    lines = body.splitlines(keepends=True)
    starts = [i for i, line in enumerate(lines) if line.rstrip("\r\n") == MARKER]
    ends = [i for i, line in enumerate(lines) if line.rstrip("\r\n") == END_MARKER]
    if len(starts) != 1 or len(ends) != 1 or starts[0] >= ends[0]:
        raise WatchError("invalid version markers in catalog tracking Issue")
    start, end = starts[0], ends[0]
    old_current = []
    old_latest = []
    for line in lines[start + 1 : end]:
        current_match = re.fullmatch(
            rf"- FlashClaw catalog client version: `({VERSION})`", line.rstrip("\r\n")
        )
        latest_match = re.fullmatch(
            rf"- Latest stable Codex release: \[`rust-v({VERSION})`\]"
            rf"\({re.escape(RELEASE_URL)}\1\)",
            line.rstrip("\r\n"),
        )
        if current_match:
            old_current.append((line, current_match[1]))
        if latest_match:
            old_latest.append((line, latest_match[1]))
    if len(old_current) != 1 or len(old_latest) != 1:
        raise WatchError("invalid version lines in catalog tracking Issue")
    if (old_current[0][1], old_latest[0][1]) == (current, latest):
        return body
    new_lines = version_block(current, latest).splitlines()
    # Replace only the two owned lines, including when notes sit inside the markers.
    for old_line, new_line in zip((old_current[0][0], old_latest[0][0]), new_lines[1:3]):
        index = lines.index(old_line, start + 1, end)
        lines[index] = new_line + old_line[len(old_line.rstrip("\r\n")) :]
    return "".join(lines)


def watch(token, *, catalog=CATALOG, api=request_json):
    current = read_catalog_version(catalog)
    latest = stable_version(api("GET", LATEST))
    print(f"FlashClaw catalog version {current}, latest stable Codex release {latest}")
    if tuple(map(int, current.split("."))) >= tuple(map(int, latest.split("."))):
        print("Catalog version is up to date")
        return

    matches = tracking_issues(api, token)
    if len(matches) > 1:
        raise WatchError("multiple open catalog tracking Issues have the same marker")
    if matches:
        issue = matches[0]
        number = issue["number"]
        body = updated_body(issue["body"], current, latest)
        if body == issue["body"]:
            print(f"Catalog tracking Issue #{number} already records these versions")
            return
        result = api("PATCH", f"{ISSUES}/{number}", token=token, payload={"body": body})
        if not isinstance(result, dict) or result.get("number") != number:
            raise WatchError(f"GitHub did not confirm update of catalog tracking Issue #{number}")
        print(f"Updated catalog tracking Issue #{number}")
        return

    body = version_block(current, latest) + (
        "\n\n- [ ] Verify catalog compatibility with the newer client version, "
        "then update `catalogClientVersion`.\n"
    )
    result = api(
        "POST",
        ISSUES,
        token=token,
        payload={
            "title": "Update the Codex catalog client version",
            "body": body,
            "labels": ["confirmed"],
        },
    )
    number = result.get("number") if isinstance(result, dict) else None
    if type(number) is not int or number < 1:
        raise WatchError("GitHub did not confirm creation of a catalog tracking Issue")
    labels = result.get("labels")
    if not isinstance(labels, list) or not any(
        isinstance(label, dict) and label.get("name") == "confirmed" for label in labels
    ):
        raise WatchError(f"GitHub created catalog tracking Issue #{number} without confirmed")
    print(f"Created catalog tracking Issue #{number}")


def main():
    try:
        token = os.environ.get("GH_TOKEN")
        if not token:
            raise WatchError("GH_TOKEN is required")
        watch(token)
    except WatchError as error:
        print(f"Codex catalog version check failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
