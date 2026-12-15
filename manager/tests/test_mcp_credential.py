"""Exercise the real setup path up to the MCP PUT with a fake Console."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
SKILL = ROOT / "agent/skills/mcp-server-management"
SECRET = 'test-secret|"&\\key'


class McpCredentialTest(unittest.TestCase):
    def setup_server(self, args, token=SECRET):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "token").write_text(token + "\n")
            (root / "template.yaml").write_text('server:\n  accessToken: ""\n')
            for tool in ("sed", "jq", "curl"):
                wrapper = root / tool
                wrapper.write_text('''#!/bin/bash
printf '%s\\n' "$@" >> args
if [[ $0 == */curl ]]; then
    if [[ "$*" == */v1/mcpServer ]]; then
        cat > body
        printf '{"success":false,"error":"test-secret"}' > "$3"
    else
        printf '{"success":true}' > "$3"
    fi
    printf 200
else
    exec REAL_TOOL "$@"
fi
'''.replace("REAL_TOOL", shutil.which(tool)))
                wrapper.chmod(0o755)
            source = (SKILL / "scripts/setup-mcp-server.sh").read_text().split("# Step 3:")[0]
            source = source.replace("source /opt/agentteams/scripts/lib/agentteams-env.sh",
                                    'log() { echo "$*" >&2; }')
            source = source.replace("/opt/agentteams/scripts/lib/gateway-api.sh", str(ROOT / "scripts/lib/gateway-api.sh"))
            (root / "cookie").write_text("session")
            result = subprocess.run(
                ["bash", "-x", "-c", source, "setup", "tool", *args,
                 "--yaml-file", "template.yaml", "--api-domain", "api.example.org"],
                cwd=root, input=token + "\n", capture_output=True, text=True,
                env={"PATH": directory + os.pathsep + os.environ["PATH"], "HIGRESS_COOKIE_FILE": str(root / "cookie")},
            )
            self.assertNotIn("test-secret", result.stdout + result.stderr)
            if (root / "args").exists():
                self.assertNotIn("test-secret", (root / "args").read_text())
            body = (root / "body").read_text() if (root / "body").exists() else None
            return result, body

    def test_chat_prefers_secure_input_and_bootstrap_uses_stdin(self):
        for doc in ("SKILL.md", "references/create-update-server.md"):
            text = (SKILL / doc).read_text()
            self.assertIn("agt gateway secure-input github", text)
            self.assertNotIn("credential via chat", text)
        startup = (ROOT / "scripts/init/start-manager-agent.sh").read_text()
        self.assertIn('github --credential-file - <<<"${AGENTTEAMS_GITHUB_TOKEN}"', startup)

    def test_file_and_stdin_preserve_special_characters(self):
        for source in ("token", "-"):
            with self.subTest(source=source):
                result, body = self.setup_server(["--credential-file", source])
                self.assertIsNotNone(body, result.stderr)
                yaml = json.loads(body)["rawConfigurations"]
                self.assertEqual(json.loads(yaml.split("accessToken: ")[1]), SECRET)

    def test_missing_empty_and_positional_credentials_are_rejected(self):
        for args in ([], ["legacy-token"], ["--credential-file", "missing"], ["--credential-file", "token"]):
            with self.subTest(args=args):
                result, body = self.setup_server(args, "")
                self.assertNotEqual(result.returncode, 0)
                self.assertIsNone(body)
