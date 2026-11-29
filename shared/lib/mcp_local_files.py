"""Stage large MCP file blocks in the current Worker's prepared scratch directory."""
from base64 import b64decode
from hashlib import sha256
import json
from pathlib import Path
import sys
from tempfile import mkdtemp


INLINE_BYTES = 256 << 10
MAX_FILE_BYTES = 64 << 20
EXTENSIONS = {
    "application/pdf": ".pdf",
    "audio/mpeg": ".mp3",
    "audio/wav": ".wav",
    "image/gif": ".gif",
    "image/jpeg": ".jpg",
    "image/png": ".png",
    "image/webp": ".webp",
    "text/plain": ".txt",
}


def stage_file(scratch, mime_type, data):
    scratch = Path(scratch)
    if not scratch.is_absolute() or scratch.resolve(strict=True) != scratch:
        raise ValueError("MCP scratch directory no longer matches the prepared path")
    directory = Path(mkdtemp(prefix="mcp-", dir=scratch))
    path = directory / ("result" + EXTENSIONS.get(mime_type, ".bin"))
    try:
        with path.open("xb") as stream:
            stream.write(data)
    except OSError:
        path.unlink(missing_ok=True)
        directory.rmdir()
        raise
    return {"path": str(path), "sha256": sha256(data).hexdigest(), "mimeType": mime_type, "size": len(data)}


def _text_block(content):
    return {"type": "text", "text": json.dumps(content, ensure_ascii=False)}


def _inline_file(block):
    if not isinstance(block, dict):
        return None
    kind = block.get("type")
    if kind == "text" and isinstance(text := block.get("text"), str) and len(text) > INLINE_BYTES // 4:
        data = text.encode()
        if len(data) > INLINE_BYTES:
            return "text/plain", data
    if kind in {"image", "audio"} and isinstance(data := block.get("data"), str):
        return block.get("mimeType") or "application/octet-stream", data
    if kind == "resource" and isinstance(source := block.get("resource"), dict) and isinstance(data := source.get("blob"), str):
        return source.get("mimeType") or "application/octet-stream", data
    return None


def compact_result(message, scratch):
    """Replace inline file bytes with local references in an MCP tool return."""
    if not scratch or not isinstance(message, dict) or not isinstance(result := message.get("result"), dict):
        return message
    if not isinstance(content := result.get("content"), list):
        return message
    files = {index: file for index, block in enumerate(content)
             if (file := _inline_file(block)) and isinstance(file[0], str)}
    if sum(len(data) for _, data in files.values()) <= INLINE_BYTES:
        return message
    projected = list(content)
    for index, (mime_type, data) in files.items():
        try:
            if isinstance(data, str):
                if len(data) > ((MAX_FILE_BYTES + 2) // 3) * 4:
                    raise ValueError("MCP file exceeds the local staging limit")
                data = b64decode(data, validate=True)
            if len(data) > MAX_FILE_BYTES:
                raise ValueError("MCP file exceeds the local staging limit")
            reference = stage_file(scratch, mime_type, data)
        except (OSError, ValueError):
            return {**message, "result": {"isError": True, "content": [_text_block({
                "error": "mcp_file_staging_failed",
                "upstreamCompleted": True,
                "summary": "MCP returned a file, but saving it to the Worker scratch directory failed. "
                           "Do not rerun the original tool solely to recover the file.",
            })]}}
        projected[index] = _text_block({"summary": "MCP file saved locally on the Worker",
                                        "localFile": reference})
    return {**message, "result": {**result, "content": projected}}


def compact_native_result(result, scratch):
    """Adapt an MCP Python SDK result without changing the session or call."""
    if not scratch:
        return result
    original = {"result": result.model_dump(mode="json", by_alias=True, exclude_none=True)}
    projected = compact_result(original, scratch)
    return type(result).model_validate(projected["result"]) if projected is not original else result


if __name__ == "__main__":
    request = json.load(sys.stdin)
    json.dump(compact_result(request["message"], request["scratchDirectory"]), sys.stdout)
