package orca

import "github.com/yasyf/cc-remote/internal/remote"

const (
	GrantFile       = memoryDir + "/credentials.json"
	GrantHelperFile = memoryDir + "/credential-helper"
	GrantBinDir     = memoryDir + "/bin"
	GrantGHFile     = GrantBinDir + "/gh"
)

var GrantScript = remote.Script(
	"umask 077",
	"mkdir -p "+GrantBinDir,
	"chmod 700 "+memoryDir+" "+GrantBinDir,
	"tmp=$(mktemp "+GrantFile+".XXXXXX)",
	`cat > "$tmp"`,
	`mv "$tmp" `+GrantFile,
	"tmp=$(mktemp "+GrantHelperFile+".XXXXXX)",
	`cat <<'CC_REMOTE_HELPER' > "$tmp"`,
	grantHelperSource,
	"CC_REMOTE_HELPER",
	`chmod 700 "$tmp"`,
	`mv "$tmp" `+GrantHelperFile,
	"tmp=$(mktemp "+GrantGHFile+".XXXXXX)",
	`printf '#!/bin/sh\nexec python3 `+GrantHelperFile+` gh "$@"\n' > "$tmp"`,
	`chmod 700 "$tmp"`,
	`mv "$tmp" `+GrantGHFile,
	"tmp=$(mktemp "+awsConfigFile+".XXXXXX)",
	`printf '[default]\ncredential_process = python3 `+GrantHelperFile+` aws\n' > "$tmp"`,
	`mv "$tmp" `+awsConfigFile,
	"rm -f "+awsFile+" "+awsKeysFile+" "+GitHubAppFile,
)

const grantHelperSource = `#!/usr/bin/env python3
from datetime import datetime
import json
import os
import re
import subprocess
import sys
import urllib.error
import urllib.request

BASE_DIR = os.path.dirname(os.path.abspath(__file__))
CRED_PATH = os.path.join(BASE_DIR, "credentials.json")
BIN_DIR = os.path.realpath(os.path.join(BASE_DIR, "bin"))
REPO_PART = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")
URL_SKIP_PREV = frozenset({
    "-b", "--body", "-t", "--title", "-m", "--message",
    "-f", "-F", "--field", "--raw-field", "-H", "--header",
    "-q", "--jq", "--template", "--body-file", "--notes",
})
API_VALUE_FLAGS = frozenset({
    "-H", "--header", "-X", "--method", "-f", "--raw-field",
    "-F", "--field", "-q", "--jq", "-t", "--template",
    "--input", "--cache", "--hostname", "-p", "--preview",
})
REPO_SUBCMDS = frozenset({
    "view", "clone", "fork", "sync", "archive", "unarchive",
    "delete", "edit", "rename", "deploy-key", "autolink",
})
PASSTHROUGH_CMDS = frozenset({"help", "version", "completion", "config"})

_git_quit = False


def fail(message, code=1):
    sys.stderr.write("cc-remote: " + message + "\n")
    sys.stderr.flush()
    if _git_quit:
        sys.stdout.write("quit=true\n")
        sys.stdout.flush()
    sys.exit(code)


def load_config():
    try:
        with open(CRED_PATH, "r", encoding="utf-8") as fh:
            data = json.load(fh)
    except OSError as exc:
        fail("cannot read credential configuration: " + str(exc))
    except ValueError as exc:
        fail("invalid credential configuration: " + str(exc))
    if not isinstance(data, dict):
        fail("invalid credential configuration")
    base_url = data.get("url")
    grant = data.get("grant")
    repo = data.get("repo", "")
    if not isinstance(base_url, str) or not base_url.startswith("https://"):
        fail("invalid credential service URL")
    if not isinstance(grant, str) or not grant:
        fail("missing credential grant")
    if not isinstance(repo, str):
        repo = ""
    return base_url.rstrip("/"), grant, repo


def error_detail(raw):
    text = raw.decode("utf-8", errors="replace").strip()
    if not text:
        return ""
    try:
        parsed = json.loads(text)
    except ValueError:
        return text
    if isinstance(parsed, dict) and isinstance(parsed.get("error"), str) and parsed["error"].strip():
        return parsed["error"].strip()
    return text


def post_json(base_url, grant, endpoint, payload=None):
    headers = {
        "Authorization": "Bearer " + grant,
        "Accept": "application/json",
    }
    if payload is None:
        body = b""
    else:
        body = json.dumps(payload).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(base_url + endpoint, data=body, headers=headers, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            raw = resp.read()
    except urllib.error.HTTPError as exc:
        try:
            detail = error_detail(exc.read(4096))
        except Exception:
            detail = ""
        finally:
            exc.close()
        msg = "credential service " + endpoint + " returned HTTP " + str(exc.code)
        if detail:
            msg += ": " + detail
        fail(msg)
    except urllib.error.URLError as exc:
        fail("credential service " + endpoint + " request failed: " + str(exc.reason))
    except OSError as exc:
        fail("credential service " + endpoint + " request failed: " + str(exc))
    try:
        data = json.loads(raw.decode("utf-8"))
    except ValueError as exc:
        fail("credential service " + endpoint + " returned invalid JSON: " + str(exc))
    if not isinstance(data, dict):
        fail("credential service " + endpoint + " returned non-object JSON")
    return data


def parse_github_repo(value):
    if not isinstance(value, str):
        return None
    text = value.strip()
    if not text:
        return None
    lower = text.lower()
    if lower.startswith("https://") or lower.startswith("http://") or lower.startswith("ssh://"):
        after = text.split("://", 1)[1]
        host_port, _, rest = after.partition("/")
        host = host_port.rsplit("@", 1)[-1].split(":", 1)[0].lower()
        if host != "github.com":
            return None
        text = rest
    elif lower.startswith("git@github.com:"):
        text = text[len("git@github.com:"):]
    elif lower.startswith("github.com/"):
        text = text[len("github.com/"):]
    elif "://" in text or ":" in text:
        return None
    text = text.split("?", 1)[0].split("#", 1)[0].lstrip("/")
    parts = [p for p in text.split("/") if p]
    if len(parts) < 2:
        return None
    owner, name = parts[0], parts[1]
    if name.endswith(".git"):
        name = name[:-4]
    if not REPO_PART.match(owner) or not REPO_PART.match(name):
        return None
    return owner + "/" + name


def parse_expiry(value):
    if not isinstance(value, str) or not value.strip():
        return None
    text = value.strip()
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    if "." in text:
        head, rest = text.split(".", 1)
        for sep in ("+", "-"):
            if sep in rest:
                _, tz = rest.split(sep, 1)
                text = head + sep + tz
                break
        else:
            text = head
    try:
        dt = datetime.fromisoformat(text)
    except ValueError:
        return None
    if dt.tzinfo is None:
        return None
    return int(dt.timestamp())


def mint_github(base_url, grant, repo):
    data = post_json(base_url, grant, "/github", {"repo": repo})
    token = data.get("token")
    if not isinstance(token, str) or not token or "\n" in token or "\r" in token:
        fail("credential service /github returned invalid token")
    return token, parse_expiry(data.get("expires_at"))


def cmd_aws():
    base_url, grant, _ = load_config()
    data = post_json(base_url, grant, "/aws")
    if (
        data.get("Version") != 1
        or not isinstance(data.get("AccessKeyId"), str)
        or not data["AccessKeyId"]
        or not isinstance(data.get("SecretAccessKey"), str)
        or not data["SecretAccessKey"]
        or not isinstance(data.get("Expiration"), str)
        or not data["Expiration"]
    ):
        fail("credential service /aws returned incomplete AWS credentials")
    if "SessionToken" in data and data["SessionToken"] is not None and not isinstance(data["SessionToken"], str):
        fail("credential service /aws returned invalid SessionToken")
    sys.stdout.write(json.dumps(data) + "\n")


def cmd_git(args):
    global _git_quit
    op = args[0] if args else ""
    if op != "get":
        return
    attrs = {}
    for line in sys.stdin:
        line = line.rstrip("\r\n")
        if not line:
            break
        if "=" in line:
            key, val = line.split("=", 1)
            attrs[key] = val
    if attrs.get("protocol") != "https" or attrs.get("host", "").lower() != "github.com":
        return
    _git_quit = True
    repo = parse_github_repo(attrs.get("path", ""))
    if not repo:
        fail("git credential helper received no GitHub repository path")
    base_url, grant, _ = load_config()
    token, expiry = mint_github(base_url, grant, repo)
    sys.stdout.write("username=x-access-token\n")
    sys.stdout.write("password=" + token + "\n")
    if expiry is not None:
        sys.stdout.write("password_expiry_utc=" + str(expiry) + "\n")


def find_real_gh():
    for entry in os.environ.get("PATH", "").split(os.pathsep):
        if not entry:
            continue
        if os.path.realpath(entry) == BIN_DIR:
            continue
        candidate = os.path.join(entry, "gh")
        if os.path.isfile(candidate) and os.access(candidate, os.X_OK):
            return candidate
    fail("gh is not on PATH", 127)


def should_passthrough_gh(args):
    if not args:
        return True
    if args[0] in PASSTHROUGH_CMDS or args[0] in ("--help", "--version"):
        return True
    for arg in args:
        if arg == "--":
            break
        if arg == "--help":
            return True
    return False


def repo_from_gh_args(args):
    bounded = []
    for arg in args:
        if arg == "--":
            break
        bounded.append(arg)
    i = 0
    while i < len(bounded):
        if i > 0 and bounded[i - 1] in URL_SKIP_PREV:
            i += 1
            continue
        arg = bounded[i]
        explicit = None
        if arg in ("-R", "--repo") and i + 1 < len(bounded):
            explicit = bounded[i + 1]
        elif arg.startswith("--repo="):
            explicit = arg[len("--repo="):]
        elif arg.startswith("-R="):
            explicit = arg[len("-R="):]
        elif arg.startswith("-R") and len(arg) > 2 and not arg[2].isspace() and "/" in arg[2:]:
            explicit = arg[2:]
        if explicit is not None:
            parsed = parse_github_repo(explicit)
            if not parsed:
                fail("invalid GitHub repository in --repo")
            return parsed
        i += 1
    env_repo = os.environ.get("GH_REPO", "")
    if env_repo:
        parsed = parse_github_repo(env_repo)
        if not parsed:
            fail("invalid GitHub repository in GH_REPO")
        return parsed
    for idx, arg in enumerate(bounded):
        if idx > 0 and bounded[idx - 1] in URL_SKIP_PREV:
            continue
        if arg.lower().startswith("https://github.com/"):
            parsed = parse_github_repo(arg)
            if parsed:
                return parsed
    if bounded and bounded[0] == "api":
        i = 1
        while i < len(bounded):
            arg = bounded[i]
            if arg in API_VALUE_FLAGS:
                i += 2
                continue
            if arg.startswith("-"):
                i += 1
                continue
            endpoint = arg.lstrip("/")
            if endpoint.startswith("repos/"):
                parsed = parse_github_repo(endpoint[len("repos/"):])
                if parsed:
                    return parsed
            break
    if len(bounded) >= 3 and bounded[0] == "repo" and bounded[1] in REPO_SUBCMDS:
        for idx in range(2, len(bounded)):
            arg = bounded[idx]
            if arg.startswith("-"):
                continue
            if idx > 2 and bounded[idx - 1] in URL_SKIP_PREV:
                continue
            if "/" in arg:
                parsed = parse_github_repo(arg)
                if parsed:
                    return parsed
    return None


def repo_from_git_cwd():
    for remote in ("origin", "upstream"):
        try:
            proc = subprocess.run(
                ["git", "remote", "get-url", remote],
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
                text=True,
                timeout=5,
                check=False,
            )
        except (OSError, subprocess.SubprocessError):
            return None
        if proc.returncode == 0:
            parsed = parse_github_repo(proc.stdout.strip())
            if parsed:
                return parsed
    return None


def cmd_gh(args):
    real_gh = find_real_gh()
    if should_passthrough_gh(args) or os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN"):
        os.execv(real_gh, [real_gh] + args)
    base_url, grant, default_repo = load_config()
    repo = repo_from_gh_args(args) or repo_from_git_cwd() or parse_github_repo(default_repo)
    if not repo:
        fail("cannot determine GitHub repository for gh; pass --repo owner/name or run inside a GitHub checkout")
    token, _ = mint_github(base_url, grant, repo)
    env = os.environ.copy()
    env["GH_TOKEN"] = token
    os.execve(real_gh, [real_gh] + args, env)


def main():
    if len(sys.argv) < 2:
        fail("usage: credential-helper <aws|git|gh> [args...]")
    mode = sys.argv[1]
    if mode == "aws":
        cmd_aws()
    elif mode == "git":
        cmd_git(sys.argv[2:])
    elif mode == "gh":
        cmd_gh(sys.argv[2:])
    else:
        fail("unknown credential helper mode: " + mode)


if __name__ == "__main__":
    main()`
