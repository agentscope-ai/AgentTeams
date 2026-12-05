import asyncio
from qwenpaw.agents.tools.shell import execute_shell_command
result = asyncio.run(execute_shell_command(command="agt get workers -o json >/dev/null && printf 'agt-pass-%s' 1773"))
assert 'agt-pass-1773' in str(result), str(result)[:400]
