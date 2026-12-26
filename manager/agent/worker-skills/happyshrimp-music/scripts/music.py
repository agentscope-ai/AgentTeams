"""Submit one HappyShrimp job or resume it without a second billable request."""
import argparse
import base64
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile
import time
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import build_opener, HTTPRedirectHandler, Request


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


opener = build_opener(NoRedirect)
MODEL = "happyshrimp-2.0"


def reference(source):
    if source.startswith("https://"):
        url = urlsplit(source)
        if not url.hostname or url.username or url.password:
            raise ValueError("Invalid reference URL")
        return {"url": source}
    path = Path(source)
    mime = {".mp3": "audio/mpeg", ".wav": "audio/wav"}.get(path.suffix.lower())
    if not mime or not path.is_file() or not 320_000 <= path.stat().st_size <= 25 * 1024**2:
        raise ValueError("Use a 320 KB–25 MB MP3 or WAV reference")
    data = base64.b64encode(path.read_bytes()).decode("ascii")
    return {"url": "data:" + mime + ";base64," + data}


def payload(args):
    prompt = (args.prompt or "").strip()
    if not prompt:
        raise ValueError("Provide a music prompt")
    if len(args.ref) > 3:
        raise ValueError("Use at most three references")
    if args.edit:
        start, end = args.edit
        if not args.ref or not 0 <= start < end <= 600 or args.seconds is not None:
            raise ValueError("Edits need audio 1 and a valid range in seconds, without --seconds")
        prompt = f"只修改音频1的第{start:g}秒至第{end:g}秒，尽量保留其他段落和总时长。{prompt}"
    if args.seconds is not None:
        if not 10 <= args.seconds <= 600:
            raise ValueError("Target duration must be 10–600 seconds")
        prompt += f"\n目标时长约{args.seconds}秒。"
    if args.instrumental:
        if args.lyrics:
            raise ValueError("Instrumental music cannot include lyrics")
        prompt += "\n纯音乐，不要人声。"
    content = {"prompt": prompt}
    if args.title:
        content["title"] = args.title
    if args.lyrics:
        content["lyrics"] = args.lyrics.read_text(encoding="utf-8").strip()
    for key, value in content.items():
        if not value or len(value) > (50 if key == "title" else 5000):
            raise ValueError("Invalid length for " + key)
    if args.ref:
        content["ref_audios"] = [reference(source) for source in args.ref]
    return {"model": MODEL, "input": content}


def safe_code(code):
    return code if isinstance(code, str) and re.fullmatch(r"[\w.:-]{1,100}", code) else "Unknown"


def api(base, key, path, body=None):
    headers = {"Authorization": "Bearer " + key}
    if body is not None:
        headers.update({"X-DashScope-Async": "enable", "Content-Type": "application/json"})
    req = Request(base + path, json.dumps(body).encode() if body is not None else None, headers)
    try:
        with opener.open(req, timeout=60) as response:
            result = json.load(response)
    except HTTPError as exc:
        try:
            code = safe_code(json.load(exc).get("code"))
        except (ValueError, AttributeError):
            code = "Unknown"
        hint = {401: "Check Beijing workspace and key",
                403: "Check model activation and permissions",
                429: "Rate limited"}.get(exc.code, "Check the provider response")
        raise ValueError(f"HTTP {exc.code} {code}: {hint}") from None
    if not isinstance(result, dict) or not isinstance(result.get("output"), dict):
        raise ValueError("Missing task output")
    return result


def download(url, destination):
    if not isinstance(url, str) or urlsplit(url).scheme != "https":
        raise ValueError("Expected an HTTPS result URL")
    # Signed URLs never receive the workspace authorization header.
    with tempfile.TemporaryDirectory(dir=destination.parent) as directory:
        tmp = Path(directory) / "audio"
        with opener.open(Request(url), timeout=120) as response, tmp.open("wb") as stream:
            shutil.copyfileobj(response, stream)
            size = response.headers.get("Content-Length")
            if size and int(size) != stream.tell():
                raise ValueError("Incomplete audio download. Resume this task")
        with tmp.open("rb") as stream:
            header = stream.read(12)
        if destination.suffix == ".wav":
            valid = header.startswith(b"RIFF") and header[8:] == b"WAVE"
        else:
            valid = header.startswith(b"ID3") or (len(header) >= 2 and header[0] == 255 and header[1] & 224 == 224)
        if not valid:
            raise ValueError("Unexpected audio file format")
        tmp.replace(destination)


def run(args):
    base = os.getenv("HAPPYSHRIMP_BASE_URL", "").rstrip("/")
    key = os.getenv("HAPPYSHRIMP_API_KEY") or os.getenv("DASHSCOPE_API_KEY")
    if not re.fullmatch(r"https://[a-zA-Z0-9-]+\.cn-beijing\.maas\.aliyuncs\.com/api/v1", base):
        raise ValueError("Set HAPPYSHRIMP_BASE_URL to your Beijing workspace HTTPS /api/v1 endpoint")
    if not key:
        raise ValueError("Set HAPPYSHRIMP_API_KEY or DASHSCOPE_API_KEY")
    state = args.state
    if args.resume:
        saved = json.loads(state.read_text())
        if saved.get("base") != base:
            raise ValueError("Resume with the original workspace")
        task = saved.get("task_id")
    else:
        body = payload(args)
        state.parent.mkdir(parents=True, exist_ok=True)
        # Reserve this version before POST. A lost response cannot safely be retried.
        with state.open("x") as f:
            json.dump({"base": base, "task_id": None}, f)
        result = api(base, key, "/services/aigc/music-generation/music-synthesis", body)
        task = result["output"].get("task_id")
        if isinstance(task, str) and re.fullmatch(r"[\w-]{1,128}", task):
            print(json.dumps({"task_id": task}), flush=True)
            with tempfile.NamedTemporaryFile("w", dir=state.parent, delete=False) as temp:
                json.dump({"base": base, "task_id": task}, temp)
            Path(temp.name).replace(state)
    if not isinstance(task, str) or not re.fullmatch(r"[\w-]{1,128}", task):
        raise ValueError("Missing task ID. Check submission history before starting another job")
    deadline = time.monotonic() + args.wait
    previous = None
    while True:
        result = api(base, key, "/tasks/" + task)
        output = result["output"]
        status = output.get("task_status")
        if status == "SUCCEEDED":
            break
        if status not in ("PENDING", "RUNNING"):
            raise ValueError(safe_code(status) + ": " + safe_code(output.get("code")))
        if previous != status:
            print(json.dumps({"task_id": task, "status": status}), flush=True)
            previous = status
        left = deadline - time.monotonic()
        if left <= 0:
            print("Still running. Use --resume with the same state.", file=sys.stderr)
            return 2
        time.sleep(min(10, left))
    args.output.mkdir(parents=True, exist_ok=True)
    files = []
    for ext, field in (("mp3", "audio_url"), ("wav", "raw_audio_url")):
        target = args.output / f"music-{task}.{ext}"
        if target.is_symlink() or (target.exists() and not target.is_file()):
            raise ValueError("Invalid output path")
        if not target.exists() or not target.stat().st_size:
            download(output.get(field), target)
        files.append(target.name)
    print(json.dumps({"task_id": task, "files": files,
                      "seconds": result.get("usage", {}).get("output_audio_duration")}))
    return 0


def parse(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--prompt")
    mode.add_argument("--resume", action="store_true")
    parser.add_argument("--state", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--title")
    parser.add_argument("--seconds", type=int)
    parser.add_argument("--instrumental", action="store_true")
    parser.add_argument("--lyrics", type=Path)
    parser.add_argument("--ref", action="append", default=[])
    parser.add_argument("--edit", type=float, nargs=2, metavar=("START", "END"))
    parser.add_argument("--wait", type=int, default=600)
    return parser.parse_args(argv)


if __name__ == "__main__":
    try:
        sys.exit(run(parse(sys.argv[1:])))
    except FileExistsError:
        sys.exit("Version already reserved. Use --resume to check a previous submission.")
    except ValueError as exc:
        sys.exit(str(exc))
    except OSError as exc:
        sys.exit(f"{type(exc).__name__}. Inspect the state and resume instead of resubmitting.")
