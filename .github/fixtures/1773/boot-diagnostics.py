import json
import re
import subprocess

target = 'agentteams-manager'
messages = subprocess.run(['docker','logs','--tail','200',target], capture_output=True, text=True)
values = set()
for name in (target,'agentteams-controller'):
    info = json.loads(subprocess.check_output(['docker','inspect',name], text=True))[0]
    values.update(v for e in info['Config'].get('Env') or [] for k, _, v in [e.partition('=')]
                  if v and len(v)>2 and re.search('pass|token|auth|secret|key', k, re.I))
for line in (messages.stdout+messages.stderr).splitlines():
    if not re.search(r'error|fatal|denied|not found|exception|invalid|required|panic|failed|cannot|Traceback', line, re.I):
        continue
    for v in values:
        line = line.replace(v,'[redacted]')
    line = re.sub(r'https?://\S+|[A-Za-z0-9_+/=.-]{30,}', '[redacted]',line)
    print(line[:250])
